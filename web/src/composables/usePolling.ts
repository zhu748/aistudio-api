import { onUnmounted } from 'vue'

export interface PollingOptions {
  /** 挂载时是否立即执行（默认 true）；恢复可见时始终刷新。 */
  immediate?: boolean
  /** 首次挂载时距已排定轮询的剩余时间；恢复可见或手动刷新仍立即执行。 */
  initialDelayMs?: number
  /** 仅标记本轮结果作废，不改变在途任务的串行补跑。 */
  onHidden?: () => void
}

const maxBackoffMs = 60_000

interface ActiveTask {
  fn: () => unknown
  intervalMs: number
  onHidden?: () => void
  timer?: number
  running: boolean
  /** 多次恢复可见撞上在途任务时，完成后只补跑一次。 */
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
    } else {
      task.failureCount = 0
      void runTask(task)
    }
  }
}

async function runTask(task: ActiveTask) {
  if (!activeTasks.has(task) || (typeof document !== 'undefined' && document.hidden)) return
  if (task.running) {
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
      void runTask(task)
    } else {
      scheduleNext(task)
    }
  }
}

function scheduleNext(task: ActiveTask, initialDelay?: number) {
  if (!activeTasks.has(task) || task.timer !== undefined || task.running
    || typeof window === 'undefined' || !window.location.protocol.startsWith('http') || document.hidden) return

  let delay = initialDelay ?? task.intervalMs
  if (task.failureCount > 1) {
    delay = Math.min(task.intervalMs * Math.pow(1.5, task.failureCount - 1), maxBackoffMs)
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
  fn: () => unknown,
  intervalMs: number,
  options: PollingOptions = {},
): void {
  const immediate = options.immediate !== false
  const task: ActiveTask = {
    fn,
    intervalMs,
    onHidden: options.onHidden,
    running: false,
    rerunPending: false,
    failureCount: 0,
  }
  // One listener for the mounted console, none after the last consumer (e.g. logout).
  if (!activeTasks.size && typeof window !== 'undefined') document.addEventListener('visibilitychange', onVisibilityChange)
  activeTasks.add(task)

  if (typeof window !== 'undefined' && window.location.protocol.startsWith('http') && !document.hidden) {
    if (immediate && !options.initialDelayMs) void runTask(task)
    else scheduleNext(task, options.initialDelayMs)
  }

  onUnmounted(() => {
    stopTaskTimer(task)
    activeTasks.delete(task)
    if (!activeTasks.size && typeof window !== 'undefined') document.removeEventListener('visibilitychange', onVisibilityChange)
  })
}
