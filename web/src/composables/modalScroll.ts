import { shallowReactive } from 'vue'

type NoticeHost = () => HTMLElement | null | undefined
const owners = shallowReactive<{ id: string; layer: number; host?: NoticeHost }[]>([])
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

export function setModalScroll(id: string, open: boolean, host?: NoticeHost) {
  const index = modalStackIndex(id)
  if (open) {
    if (index !== -1) return
    if (!owners.length) {
      previousOverflow = document.body.style.overflow
      document.body.style.overflow = 'hidden'
    }
    owners.push({ id, layer: ++layer, host })
  } else if (index !== -1) {
    owners.splice(index, 1)
    if (!owners.length) document.body.style.overflow = previousOverflow
  }
}
