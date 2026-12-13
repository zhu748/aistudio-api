import { getCurrentScope, onScopeDispose, ref, type EffectScope } from 'vue'

export interface ConfirmOptions {
  title?: string
  message: string
  confirmText?: string
  cancelText?: string
  variant?: 'danger' | 'warning' | 'primary'
}

const isOpen = ref(false)
const options = ref<ConfirmOptions>({
  title: '操作确认',
  message: '',
  confirmText: '确认',
  cancelText: '取消',
  variant: 'danger',
})

let pending: { owner: EffectScope | undefined; resolve: (value: boolean) => void } | undefined

function finish(confirmed: boolean) {
  const request = pending
  pending = undefined
  isOpen.value = false
  request?.resolve(confirmed)
}

export function useConfirm() {
  // The dialog lives above the router. Back navigation can unmount the
  // requester without unmounting the dialog itself.
  const owner = getCurrentScope()
  if (owner) onScopeDispose(() => {
    if (pending?.owner === owner) finish(false)
  })

  function confirm(opts: ConfirmOptions | string): Promise<boolean> {
    if (owner && !owner.active) return Promise.resolve(false)
    pending?.resolve(false)

    const config = typeof opts === 'string' ? { message: opts } : opts
    options.value = {
      title: config.title || '操作确认',
      message: config.message,
      confirmText: config.confirmText || '确认执行',
      cancelText: config.cancelText || '取消',
      variant: config.variant || 'danger',
    }

    return new Promise<boolean>((resolve) => {
      pending = { owner, resolve }
      isOpen.value = true
    })
  }

  return {
    isOpen,
    options,
    confirm,
    handleConfirm: () => finish(true),
    handleCancel: () => finish(false),
  }
}
