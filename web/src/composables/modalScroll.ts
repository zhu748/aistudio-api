import { shallowReactive } from 'vue'

type ElementRef = () => HTMLElement | null | undefined
type Modal = { id: string; host: ElementRef; panel: ElementRef; close: () => void }
const owners = shallowReactive<(Modal & { layer: number })[]>([])
let layer = 0
let previousOverflow = ''

export function isTopModal(id: string) {
  return topModal()?.id === id
}

export function modalStackIndex(id: string) {
  return owners.findIndex(owner => owner.id === id)
}

// Follow the same stack as Escape and Tab. A dialog's DOM ref may be
// populated after it opens, or cleared before its exit transition ends.
export function topModal() {
  return owners.at(-1)
}

function isTabStop(node: HTMLElement) {
  // Measuring controls in a closed disclosure can lay out the entire preview
  // and even report a rectangle for a control that cannot take focus.
  return node.tabIndex >= 0 && !node.matches(':disabled') &&
    !node.closest('details:not([open]) > :not(summary)') && node.getClientRects().length > 0
}

function handleKeydown(e: KeyboardEvent) {
  // 输入法候选窗口先处理 Escape 和 Tab，不关闭弹窗或移动焦点。
  if (e.defaultPrevented || e.isComposing || e.keyCode === 229) return
  const owner = topModal()
  if (!owner) return
  if (e.key === 'Escape') {
    e.stopImmediatePropagation()
    if (!e.repeat) owner.close()
  } else if (e.key === 'Tab') {
    const dialog = owner.panel()
    if (!dialog) return
    const active = document.activeElement
    const nodes = [
      ...dialog.querySelectorAll<HTMLElement>('button, a[href], input, select, textarea, summary, [tabindex]'),
    ]
    if (!e.shiftKey) nodes.reverse() // Search the exit edge first; native Tab needs no destination.
    const edge = nodes.find(isTabStop)
    // A loading button can become disabled while focused, or send focus back to the body.
    const lostFocus = !dialog.contains(active) || active?.matches(':disabled')
    const atEdge = active === edge || (e.shiftKey && active === dialog)
    if (lostFocus || atEdge || !edge) {
      e.preventDefault()
      const next = (edge && nodes.reverse().find(isTabStop)) ?? dialog
      next.focus()
    }
  }
}

// The body can receive the key after a click on a non-focusable label.
// Listen once for the whole stack, only while it owns the scroll lock.
export function pushModal(owner: Modal) {
  if (modalStackIndex(owner.id) !== -1) return
  if (!owners.length) {
    previousOverflow = document.body.style.overflow
    document.body.style.overflow = 'hidden'
    window.addEventListener('keydown', handleKeydown)
  }
  owners.push({ ...owner, layer: ++layer })
}

export function removeModal(id: string) {
  const index = modalStackIndex(id)
  if (index === -1) return
  owners.splice(index, 1)
  if (!owners.length) {
    window.removeEventListener('keydown', handleKeydown)
    document.body.style.overflow = previousOverflow
  }
}
