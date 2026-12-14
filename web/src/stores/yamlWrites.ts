import { defineStore } from 'pinia'

// A PUT can outlive the settings page. Share its session and invalidation
// counter, never the YAML, credentials or the editor's draft.
export const useYamlWrites = defineStore('yamlWrites', {
  state: () => ({ pending: null as number | null, revision: 0 }),
})
