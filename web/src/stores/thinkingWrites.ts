import { defineStore } from 'pinia'

// A replacement page may await a PUT, but never adopts another card's
// receipt or edits. Only detached or uncertain writes need a fresh directory.
export const useThinkingWrites = defineStore('thinkingWrites', {
  state: () => ({
    pending: null as { session: number; done: Promise<void> } | null,
    revision: 0,
  }),
})
