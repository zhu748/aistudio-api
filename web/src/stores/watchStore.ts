// Pinia scopes outlive the component that first opens a store. Vue's watch
// captures that component for error handling even with flush: 'sync'. Use
// the synchronous watcher from the same reactivity runtime, scoped to Pinia.
// eslint-disable-next-line vue/prefer-import-from-vue -- the component wrapper is not equivalent
export { watch as watchStore } from '@vue/reactivity'
