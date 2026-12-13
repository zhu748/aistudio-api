import { defineStore } from 'pinia'

export type LoggingAction = 'save' | 'success' | 'all'

// Saving can switch the snapshot directory or prune files. Share one lock
// with both clear actions, never the submitted values or the page draft.
export const useLoggingWrites = defineStore('loggingWrites', {
  state: () => ({
    pending: null as { session: number; action: LoggingAction } | null,
    revision: 0,
    inventoryRevision: 0,
  }),
})
