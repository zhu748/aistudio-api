import { computed, onScopeDispose, reactive, ref, watch } from 'vue'
import { operationsApi, type ProxyCheck } from '@/api/operations.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { useAccountsStore, type AccountEdits } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { AccountWithStats } from '@/types'
import { errorMessage } from '@/utils/errors.ts'

type TextField = 'name' | 'notes'
type EditField = keyof AccountEdits

const MASK = '***'
const MASKED_PROXY_MESSAGE = '代理凭据已隐藏。请填写完整的新代理地址（需要认证时填入实际凭据），或清空以使用全局代理。'

// 只识别代理凭据位置的占位符，不把域名、备注或普通星号当作隐藏凭据。
function hasMaskedProxyCredentials(proxy: string, wasMasked = false): boolean {
  const [authority] = proxy.replace(/^(?:[a-z][a-z0-9+.-]*:\/\/|(?:turns?|sstp):)/i, '').split(/[/?#]/, 1)
  if (authority.startsWith(MASK + '@') || /^[^?#]*\?(?:[^#]*&)?password=\*{3}(?:[&#]|$)/i.test(proxy)) return true
  if (!wasMasked) return false

  // 从遮盖地址修改时，也不能把占位符留下作为用户名或密码；包括 host:port:user:pass 简写。
  const at = authority.lastIndexOf('@')
  const userinfo = at >= 0 ? authority.slice(0, at) : /^[\w.-]+:\d{2,5}:(.+)$/.exec(authority)?.[1] ?? ''
  const colon = userinfo.indexOf(':')
  return colon >= 0 && (userinfo.slice(0, colon) === MASK || userinfo.slice(colon + 1) === MASK)
}

export function useAccountEdit(
  props: { modelValue: boolean; account: AccountWithStats | null },
  close: () => void,
) {
  const store = useAccountsStore()
  const toast = useToastStore()
  const text = reactive({ name: '', notes: '' })
  const inputProxy = ref('')
  const compositionStartValue = ref<string | null>(null)
  const composing = computed(() => compositionStartValue.value !== null)
  const proxyError = ref('')
  const checks = ref<ProxyCheck[]>([])
  const testing = ref(false)
  const checkLatest = useLatest()
  const saving = computed(() => !!props.modelValue && !!props.account && store.isSavingAccount(props.account.id))
  let owner: {
    id: string
    maskedProxyAtOpen: string | null
    proxySettled: boolean
    edited: Set<EditField>
    fieldRevision: Record<EditField, number>
    revision: number
  } | null = null

  function markEdited(field: EditField) {
    if (!owner) return
    owner.edited.add(field)
    owner.fieldRevision[field]++
    owner.revision++
  }

  function startComposition(event: CompositionEvent) {
    // 组字时 v-model 尚未更新。只让旧保存失去关窗权，不能把候选字当作已修改字段。
    compositionStartValue.value = (event.target as HTMLInputElement | HTMLTextAreaElement).value
    if (owner) owner.revision++
  }
  function endComposition() {
    compositionStartValue.value = null
  }

  function input(field: TextField) {
    return computed({
      get: () => text[field],
      set(value: string) {
        // Vue 在 compositionend / change 冒泡前也会为取消组字派发 input。
        // 对比组字前的 DOM 值（textarea 会规范化换行），避免把取消当成还原旧值。
        if (value === compositionStartValue.value) return
        text[field] = value
        // 即使重新输入了屏幕上相同的旧值，也可能是在明确还原刚保存的字段。
        markEdited(field)
      },
    })
  }
  function resetCheck() {
    checkLatest.invalidate()
    checks.value = []
    testing.value = false
    proxyError.value = ''
  }
  watch(inputProxy, () => {
    resetCheck()
    markEdited('proxy_url')
  }, { flush: 'sync' })
  watch(() => props.modelValue ? props.account?.id : undefined, (id) => {
    owner = null
    endComposition()
    resetCheck()
    if (!id || !props.account) return
    const account = store.accounts.find((a) => a.id === id) ?? props.account
    text.name = (Object.prototype.hasOwnProperty.call(account, 'name') ? account.name : props.account.name) || ''
    text.notes = (Object.prototype.hasOwnProperty.call(account, 'notes') ? account.notes : props.account.notes) || ''
    inputProxy.value = account.proxy_url || ''
    const proxy = inputProxy.value.trim()
    owner = {
      id,
      maskedProxyAtOpen: hasMaskedProxyCredentials(proxy) ? proxy : null,
      proxySettled: false,
      edited: new Set(),
      fieldRevision: { name: 0, notes: 0, proxy_url: 0 },
      revision: 0,
    }
  }, { immediate: true, flush: 'sync' })
  onScopeDispose(() => {
    owner = null
    checkLatest.invalidate()
  })

  function rejectMaskedProxy(proxy: string, wasMasked: boolean) {
    if (!hasMaskedProxyCredentials(proxy, wasMasked)) return false
    proxyError.value = MASKED_PROXY_MESSAGE
    return true
  }

  async function testProxy() {
    if (!owner || testing.value || composing.value) return
    const raw = inputProxy.value.trim()
    if (rejectMaskedProxy(raw, owner.maskedProxyAtOpen !== null)) return
    const isLatest = checkLatest.begin()
    checks.value = []
    testing.value = true
    try {
      const result = await operationsApi.testProxy(raw ? { proxy_url: raw } : {})
      if (!isLatest()) return
      checks.value = result.checks
      const failed = result.checks.filter((c) => !c.ok)
      if (failed.length) toast.error(`代理连通性测试：${failed.length}/${result.checks.length} 项未通过`)
      else toast.success('代理连通性测试全部通过')
    } catch (err) {
      if (isLatest()) toast.error(errorMessage(err, '诊断失败'))
    } finally {
      if (isLatest()) testing.value = false
    }
  }

  async function handleSave() {
    const opened = owner
    const name = text.name.trim()
    if (!opened || !name || saving.value || composing.value) return
    const revision = opened.revision
    const fieldRevision = { ...opened.fieldRevision }
    const proxy = inputProxy.value.trim()
    const edits: AccountEdits = {}
    if (opened.edited.has('proxy_url')) {
      if (!opened.proxySettled && proxy === opened.maskedProxyAtOpen) {
        // 回到打开时的脱敏显示表示未更改代理，不等于重新填写了原凭据。
        opened.edited.delete('proxy_url')
      } else {
        if (rejectMaskedProxy(proxy, opened.maskedProxyAtOpen !== null)) return
        edits.proxy_url = proxy || null
      }
    }
    proxyError.value = ''
    if (opened.edited.has('notes')) edits.notes = text.notes
    if (opened.edited.has('name')) edits.name = name
    // 提交的是此刻的账号和草稿，不在 await 后重新读取父组件选中的账号。
    const saved = await store.saveAccountEdits(opened.id, edits, (field) => {
      if (owner !== opened) return
      if (field === 'proxy_url') opened.proxySettled = true
      // 上次已处理的字段不能在下次保存时顺带重写；等待期间真正再编辑则保留新意图。
      if (opened.fieldRevision[field] === fieldRevision[field]) opened.edited.delete(field)
    })
    if (saved && owner === opened && opened.revision === revision && inputProxy.value.trim() === proxy) close()
  }

  return {
    inputName: input('name'), inputNotes: input('notes'), inputProxy, proxyError, checks, testing, saving,
    composing, startComposition, endComposition, resetCheck, testProxy, handleSave,
  }
}
