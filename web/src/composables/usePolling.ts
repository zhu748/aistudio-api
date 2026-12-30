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

// Each mounted consumer owns its timer, even when callbacks are shared.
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
  if (!activeTasks.has(task) || document.hidden) return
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
  if (!activeTasks.has(task) || task.timer !== undefined || task.running || document.hidden) return

  const delay = task.failureCount > 1
    ? Math.min(task.intervalMs * 1.5 ** (task.failureCount - 1), maxBackoffMs)
    : initialDelay ?? task.intervalMs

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
  if (typeof window === 'undefined' || !/^https?:$/.test(window.location.protocol)) return
  const task: ActiveTask = {
    fn,
    intervalMs,
    onHidden: options.onHidden,
    running: false,
    rerunPending: false,
    failureCount: 0,
  }
  // One listener for the mounted console, none after the last consumer (e.g. logout).
  if (!activeTasks.size) document.addEventListener('visibilitychange', onVisibilityChange)
  activeTasks.add(task)

  if (!document.hidden) {
    const delay = options.initialDelayMs
    if (options.immediate === false || delay) scheduleNext(task, delay)
    else void runTask(task)
  }

  onUnmounted(() => {
    stopTaskTimer(task)
    activeTasks.delete(task)
    if (!activeTasks.size) document.removeEventListener('visibilitychange', onVisibilityChange)
  })
}
