import { shallowReactive } from 'vue'

const owners = shallowReactive<string[]>([])
let previousOverflow = ''

export function isTopModal(id: string) {
  return owners.at(-1) === id
}

export function modalStackIndex(id: string) {
  return owners.indexOf(id)
}

export function setModalScroll(id: string, open: boolean) {
  const index = modalStackIndex(id)
  if (open) {
    if (index !== -1) return
    if (!owners.length) {
      previousOverflow = document.body.style.overflow
      document.body.style.overflow = 'hidden'
    }
    owners.push(id)
  } else if (index !== -1) {
    owners.splice(index, 1)
    if (!owners.length) document.body.style.overflow = previousOverflow
  }
}
