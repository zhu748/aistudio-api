import { createRenderer } from 'vue'

// Mount real setup/lifecycles and Pinia without building a synthetic DOM.
// Tests of layout, focus or actual rendered controls use their own renderer.
export function createHeadlessRenderer(createElement: () => object = () => ({})) {
  return createRenderer<object, object>({
    createElement, createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
    parentNode: () => null, nextSibling: () => null,
  })
}

export const headlessRenderer = createHeadlessRenderer()
