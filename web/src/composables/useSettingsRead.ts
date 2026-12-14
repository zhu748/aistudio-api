import { watch, type WatchSource } from 'vue'

// Switching categories retires feedback, not the data or a pending write.
// Only an in-flight post-write check can be shared across visits.
export function useSettingsRead<T>(
  category: WatchSource,
  read: (sameVisit: () => boolean, force: boolean) => Promise<T>,
) {
  let visit = 0
  let pending: { task: Promise<T>; owner: { visit: number }; verification: boolean } | undefined
  watch(category, () => { visit++ }, { flush: 'sync' })

  function start(intent: 'read' | 'verify' | 'force') {
    const owner = { visit }
    const task = read(() => owner.visit === visit, intent === 'force')
    // A forced directory sync is not equivalent to the normal settings GET.
    pending = intent === 'force' ? undefined : { task, owner, verification: intent === 'verify' }
    const finish = () => { if (pending?.task === task) pending = undefined }
    void task.then(finish, finish)
    return task
  }

  function refresh(queuedAfterWrite = false) {
    if (pending && (pending.verification || pending.owner.visit === visit)) {
      // This visit explicitly asked for the result, including any error detail.
      pending.owner.visit = visit
      return pending.task
    }
    return start(queuedAfterWrite ? 'verify' : 'read')
  }

  return { refresh, reconcile: () => start('verify'), force: () => start('force') }
}
