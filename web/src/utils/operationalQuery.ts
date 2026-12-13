import type { LocationQuery } from 'vue-router'

// The gateway takes the final occurrence. Vue Router uses null for a bare
// parameter, which is explicitly empty, not an absent key.
export function lastQueryValue(value: LocationQuery[string] | undefined): string | undefined {
  const last = Array.isArray(value) ? value[value.length - 1] : value
  return last === null ? '' : last
}
