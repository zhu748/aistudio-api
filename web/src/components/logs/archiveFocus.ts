import type { LogPage } from '@/api/operations.ts'

// A screen point is only a place to look, never the identity of a log row.
// Keep neither the request ID, message nor a DOM node in the return buffer.
export interface ArchiveFocus {
  x: number
  y: number
  top: number
  proof?: Promise<ArrayBuffer | undefined>
}

function rowAt(list: HTMLElement, link: Element, page: LogPage) {
  return page.items[Array.from(list.children).findIndex(row => row.contains(link))]
}

function proof(page: LogPage, row: LogPage['items'][number]) {
  // Refuse even a potential repeat on either page. The ring sequence alone
  // can recur after a restart; compare all fields, including nested metadata.
  if (page.partial || typeof row.message !== 'string' || row.message.length > 16384) return
  const matches = page.items.filter(other => other.request_id === row.request_id &&
    other.ts_ms === row.ts_ms && other.message === row.message)
  if (matches.length !== 1) return
  try {
    const json = JSON.stringify([page.source, row])
    if (json.length <= 32768)
      return crypto.subtle?.digest('SHA-256', new TextEncoder().encode(json)).catch(() => undefined)
  } catch {
    // Optional on insecure origins and in restricted browsers.
  }
}

export function captureArchiveFocus(list: HTMLElement, page: LogPage, request: string): ArchiveFocus | undefined {
  const link = list.querySelector('a:focus')
  if (!link) return
  const row = rowAt(list, link, page)
  if (!row || row.request_id !== request) return
  const rect = link.getBoundingClientRect()
  const x = rect.left + rect.width / 2, y = rect.top + rect.height / 2
  if (document.elementFromPoint(x, y) !== link) return
  return { x, y, top: window.scrollY, proof: proof(page, row) }
}

export async function archiveFocusTarget(saved: ArchiveFocus, list: HTMLElement, page: LogPage) {
  const hit = document.elementFromPoint(saved.x, saved.y)
  if (!hit || !list.contains(hit)) return
  const link = hit.closest('a')
  const row = link && rowAt(list, link, page)
  if (saved.proof && link && row?.request_id) {
    const [before, after] = await Promise.all([saved.proof, proof(page, row)])
    if (before && after) {
      const bytes = new Uint8Array(after)
      if (new Uint8Array(before).every((b, i) => b === bytes[i])) return link
    }
  }
  // A changed, ambiguous or unverifiable row must not arm a different link.
  return list.parentElement
}
