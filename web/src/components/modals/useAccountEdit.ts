import { computed, onScopeDispose, reactive, ref, watch } from 'vue'
import { operationsApi, type ProxyCheck } from '@/api/operations.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { useAccountsStore, type AccountEdits } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { AccountWithStats } from '@/types'
import { errorMessage } from '@/utils/errors.ts'

type TextField = 'name' | 'notes'
type EditField = keyof AccountEdits

export function useAccountEdit(
  props: { modelValue: boolean; account: AccountWithStats | null },
  close: () => void,
) {
  const store = useAccountsStore()
  const toast = useToastStore()
  const text = reactive({ name: '', notes: '' })
  const inputProxy = ref('')
  const checks = ref<ProxyCheck[]>([])
  const testing = ref(false)
  const checkLatest = useLatest()
  const saving = computed(() => !!props.modelValue && !!props.account && store.isSavingAccount(props.account.id))
  let owner: {
    id: string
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

  function input(field: TextField) {
    return computed({
      get: () => text[field],
      set(value: string) {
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
  }
  watch(inputProxy, () => {
    resetCheck()
    markEdited('proxy_url')
  }, { flush: 'sync' })
  watch(() => props.modelValue ? props.account?.id : undefined, (id) => {
    owner = null
    resetCheck()
    if (!id || !props.account) return
    const account = store.accounts.find((a) => a.id === id) ?? props.account
    text.name = (Object.prototype.hasOwnProperty.call(account, 'name') ? account.name : props.account.name) || ''
    text.notes = (Object.prototype.hasOwnProperty.call(account, 'notes') ? account.notes : props.account.notes) || ''
    inputProxy.value = account.proxy_url || ''
    owner = {
      id, edited: new Set(), fieldRevision: { name: 0, notes: 0, proxy_url: 0 }, revision: 0,
    }
  }, { immediate: true, flush: 'sync' })
  onScopeDispose(() => {
    owner = null
    checkLatest.invalidate()
  })

  async function testProxy() {
    if (!owner || testing.value) return
    const isLatest = checkLatest.begin()
    const raw = inputProxy.value.trim()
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
    if (!opened || !name || saving.value) return
    const revision = opened.revision
    const fieldRevision = { ...opened.fieldRevision }
    const proxy = inputProxy.value.trim()
    const edits: AccountEdits = {}
    if (opened.edited.has('proxy_url')) edits.proxy_url = proxy || null
    if (opened.edited.has('notes')) edits.notes = text.notes
    if (opened.edited.has('name')) edits.name = name
    // 提交的是此刻的账号和草稿，不在 await 后重新读取父组件选中的账号。
    const saved = await store.saveAccountEdits(opened.id, edits, (field) => {
      if (owner !== opened) return
      // 上次已处理的字段不能在下次保存时顺带重写；等待期间真正再编辑则保留新意图。
      if (opened.fieldRevision[field] === fieldRevision[field]) opened.edited.delete(field)
    })
    if (saved && owner === opened && opened.revision === revision && inputProxy.value.trim() === proxy) close()
  }

  return { inputName: input('name'), inputNotes: input('notes'), inputProxy, checks, testing, saving, testProxy, handleSave }
}
