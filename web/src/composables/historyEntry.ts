export type HistoryEntry = { position: number; path: string }

// At popstate the browser has already moved. Accept only the router's
// matching position; never write application data into browser history.
export function historyEntry(path: string): HistoryEntry | undefined {
  const state = window.history.state
  if (state?.current === path && Number.isSafeInteger(state.position)) return { path, position: state.position }
}
