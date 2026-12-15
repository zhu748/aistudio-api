import { onUnmounted } from 'vue'

export interface PollingOptions {
  /** 是否在挂载或恢复可见时立即执行一次（默认 true） */
  immediate?: boolean
  /** 首次挂载时距已排定轮询的剩余时间；恢复可见或手动刷新仍立即执行。 */
  initialDelayMs?: number
  /** 最大错误退避间隔（毫秒，默认 60000ms） */
  maxBackoffMs?: number
  /** 仅标记本轮结果作废，不改变在途任务的串行补跑。 */
  onHidden?: () => void
}

export interface PollingHandle {
  /** 立即执行一次回调 */
  run: () => void
  /** 暂停轮询（可恢复） */
  pause: () => void
  /** 恢复轮询 */
  resume: () => void
}

interface ActiveTask {
  fn: () => unknown | Promise<unknown>
  intervalMs: number
  maxBackoffMs: number
  onHidden?: () => void
  timer?: number
  paused: boolean
  running: boolean
  /** 手动 run() 撞上在途执行时的补跑标记：完成后立即补一次，
   *  原先直接 no-op 会让用户以为刷新了实际没有 */
  rerunPending: boolean
  failureCount: number
}

// 用 Set 而非以 key 为键的 Map：以 key 为键时两个同 key 消费者会互相覆盖
// 注册项，先卸载者还会无条件删掉共享条目，使另一个的计时器不再被页面隐藏冻结。
const activeTasks = new Set<ActiveTask>()

function onVisibilityChange() {
  for (const task of activeTasks) {
    if (document.hidden) {
      stopTaskTimer(task)
      if (task.running) task.onHidden?.()
    } else if (!task.paused) {
      task.failureCount = 0
      void runTask(task)
    }
  }
}

async function runTask(task: ActiveTask) {
  if (!activeTasks.has(task) || (typeof document !== 'undefined' && document.hidden)) return
  if (task.running) {
    // 手动刷新撞上在途轮询：标记补跑而非静默丢弃
    task.rerunPending = true
    return
  }
  stopTaskTimer(task)
  task.running = true
  try {
    const result = await task.fn()
    task.failureCount = result === false ? task.failureCount + 1 : 0
  } catch (err) {
    task.failureCount++
    console.debug('[usePolling] task execution error (consecutive failures: %d):', task.failureCount, err)
  } finally {
    task.running = false
    if (task.rerunPending) {
      task.rerunPending = false
      // 卸载只丢弃本注册项的补跑；仍挂载且暂停的任务允许手动刷新。
      void runTask(task)
    } else {
      scheduleNext(task)
    }
  }
}

function scheduleNext(task: ActiveTask, initialDelay?: number) {
  if (!activeTasks.has(task) || task.timer !== undefined || task.paused || task.running
    || typeof window === 'undefined' || !window.location.protocol.startsWith('http') || document.hidden) return

  let delay = initialDelay ?? task.intervalMs
  if (task.failureCount > 1) {
    delay = Math.min(task.intervalMs * Math.pow(1.5, task.failureCount - 1), task.maxBackoffMs)
  }

  task.timer = window.setTimeout(() => {
    task.timer = undefined
    void runTask(task)
  }, delay)
}

function stopTaskTimer(task: ActiveTask) {
  if (task.timer !== undefined) {
    clearTimeout(task.timer)
    task.timer = undefined
  }
}

/**
 * 页面可见时周期性调度的统一轮询管理。
 * 支持页面隐藏自动冻结、失败指数退避与销毁自动释放。
 */
export function usePolling(
  fn: () => unknown | Promise<unknown>,
  intervalMs: number,
  options: PollingOptions = {},
): PollingHandle {
  const immediate = options.immediate !== false
  const maxBackoffMs = options.maxBackoffMs || 60000

  const task: ActiveTask = {
    fn,
    intervalMs,
    maxBackoffMs,
    onHidden: options.onHidden,
    paused: false,
    running: false,
    rerunPending: false,
    failureCount: 0,
  }
  // One listener for the mounted console, none after the last consumer (e.g. logout).
  if (!activeTasks.size && typeof window !== 'undefined') document.addEventListener('visibilitychange', onVisibilityChange)
  activeTasks.add(task)

  if (typeof window !== 'undefined' && window.location.protocol.startsWith('http')) {
    if (!document.hidden) {
      if (immediate && !options.initialDelayMs) {
        void runTask(task)
      } else {
        scheduleNext(task, options.initialDelayMs)
      }
    }
  }

  const handle: PollingHandle = {
    run: () => {
      void runTask(task)
    },
    pause: () => {
      task.paused = true
      stopTaskTimer(task)
    },
    resume: () => {
      task.paused = false
      task.failureCount = 0
      scheduleNext(task)
    },
  }

  onUnmounted(() => {
    stopTaskTimer(task)
    activeTasks.delete(task)
    if (!activeTasks.size && typeof window !== 'undefined') document.removeEventListener('visibilitychange', onVisibilityChange)
  })

  return handle
}
