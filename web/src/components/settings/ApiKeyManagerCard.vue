<script setup lang="ts">
import { computed, ref, shallowRef, onMounted, onScopeDispose, watch } from 'vue'
import { useSettingsCardReady, useSettingsTable } from '@/composables/settingsReturn.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { systemApi } from '@/api/system.ts'
import { useApiKeyWrites } from '@/stores/apiKeyWrites.ts'
import { useToastStore } from '@/stores/toast.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import type { ApiKeyItem } from '@/types'
import SettingsCardHeader from './SettingsCardHeader.vue'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'
import { useClipboard } from '@/composables/useClipboard.ts'
import {
  Key,
  Plus,
  Copy,
  Check,
  Eye,
  EyeOff,
  Trash2,
  Edit2,
  ShieldCheck,
  AlertTriangle,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const props = defineProps<{ visible: boolean; webPasswordSet?: boolean }>()
const toast = useToastStore()
const { confirm } = useConfirm()

// A cached static header can retain the entire detached table, including
// row actions, when a refresh fails or returns an empty list.
const columns = [
  ['备注名称', 'py-2.5 px-4'],
  ['API 密钥 (Token)', 'py-2.5 px-4'],
  ['创建时间', 'py-2.5 px-4'],
  ['操作', 'py-2.5 px-4 text-right'],
] as const

// Each GET replaces the entire validated list. Edits have their own drafts.
const apiKeys = shallowRef<ApiKeyItem[]>([])
const loading = ref(true)
const readError = ref(false)
const setKeyTable = useSettingsTable('apikeys')
useSettingsCardReady(() => loading.value ? undefined : !readError.value)
const reads = useReadOwner()
const owner = getTokenGeneration()
let active = true
const current = () => active && owner === getTokenGeneration()
onScopeDispose(() => { active = false })
const visibleKeys = ref<Set<string>>(new Set())
const { copy, copied } = useClipboard()

// Create Key Modal
const createModalOpen = ref(false)
const newKeyName = ref('')
const customKeyValue = ref('')

// Edit Key Name Modal
const editModalOpen = ref(false)
const editingKey = ref<ApiKeyItem | null>(null)
const editKeyNameInput = ref('')

const writes = useApiKeyWrites()
const saving = computed(() => writes.pending === owner)
const draft = useLatest()
watch([createModalOpen, newKeyName, customKeyValue, editModalOpen, editingKey, editKeyNameInput],
  draft.invalidate, { flush: 'sync' })

// Older servers may omit metadata. Invalid flags must not silently turn
// a read-only or masked row into an editable or copyable one.
function validKeyRow(item: ApiKeyItem) {
  return typeof item?.key === 'string' && item.key.trim() !== '' && typeof item.name === 'string' &&
    (item.id === undefined || typeof item.id === 'string') &&
    (item.created_at == null || typeof item.created_at === 'string') &&
    (item.created_by_ip == null || typeof item.created_by_ip === 'string') &&
    (item.source === undefined || item.source === 'config' || item.source === 'env') &&
    (item.masked === undefined || typeof item.masked === 'boolean')
}

// A reveal lasts only while the row remains available on this visit.
function replaceKeys(keys: ApiKeyItem[]) {
  if (visibleKeys.value.size) {
    const kept = new Set<string>()
    for (const item of keys) {
      const id = keyOf(item)
      if (!isMasked(item) && visibleKeys.value.has(id)) kept.add(id)
    }
    visibleKeys.value = kept
  }
  apiKeys.value = keys
}

async function loadApiKeys() {
  if (!current()) return refreshSuperseded
  const signal = reads.begin()
  if (!signal) return refreshSuperseded
  loading.value = true
  readError.value = false
  try {
    const keys = await systemApi.listApiKeys(signal)
    if (!current() || !reads.owns(signal)) return refreshSuperseded
    if (!Array.isArray(keys) || !keys.every(validKeyRow)) throw new Error('客户端密钥列表格式无效')
    replaceKeys(keys)
    return true
  } catch (err: unknown) {
    if (!current() || !reads.owns(signal)) return refreshSuperseded
    replaceKeys([])
    readError.value = true
    toast.error(errorMessage(err, '获取 API Key 列表失败'))
    return false
  } finally {
    if (current() && reads.owns(signal)) loading.value = false
    reads.finish(signal)
  }
}

onMounted(() => { void loadApiKeys() })
usePageRefresh(() => props.visible ? loadApiKeys() : undefined)
watch([() => props.visible, () => writes.revision], ([visible]) => {
  if (!visible) {
    reads.cancel()
    visibleKeys.value.clear()
  } else void loadApiKeys() // Returning from another tab can also pick up YAML changes.
})

function keyOf(item: ApiKeyItem): string {
  return item.id || item.key
}

function isReadonly(item: ApiKeyItem): boolean {
  return item.source === 'env'
}

function isMasked(item: ApiKeyItem): boolean {
  return item.masked === true
}

function toggleVisibility(key: string) {
  if (visibleKeys.value.has(key)) {
    visibleKeys.value.delete(key)
  } else {
    visibleKeys.value.add(key)
  }
}

function maskKey(key: string): string {
  if (key.length <= 12) return '••••••••••••'
  return `${key.slice(0, 8)}••••••••${key.slice(-4)}`
}

function handleCopy(key: string) {
  void copy(key, key, '已复制 API Key 到剪贴板')
}

function openCreateModal() {
  newKeyName.value = ''
  customKeyValue.value = ''
  createModalOpen.value = true
}

async function save<T>(send: () => Promise<T>, success: (result: T, unchanged: boolean) => void, failure: string) {
  if (!current() || saving.value) return
  const unchanged = draft.begin()
  writes.pending = owner
  try {
    const result = await send()
    if (owner !== getTokenGeneration()) return
    // 由当前挂载的页面对账；仅发起者可提示成功或关闭原草稿。
    writes.revision++
    if (active) success(result, unchanged())
  } catch (err: unknown) {
    if (current()) toast.error(errorMessage(err, failure))
  } finally {
    if (writes.pending === owner) writes.pending = null
  }
}

function handleCreateKey() {
  if (!createModalOpen.value) return
  return save(
    () => systemApi.createApiKey({
      name: newKeyName.value.trim() || 'API Key',
      key: customKeyValue.value.trim() || undefined,
    }),
    (created, unchanged) => {
      toast.success(`成功创建 API Key: ${created.name}`)
      if (unchanged) {
        createModalOpen.value = false
        newKeyName.value = ''
        customKeyValue.value = ''
      }
    },
    '创建 API Key 失败',
  )
}

function openEditModal(item: ApiKeyItem) {
  if (isReadonly(item)) {
    toast.error('环境变量注入的 Key 为只读，请在部署平台修改 AISTUDIO_API_KEYS')
    return
  }
  editingKey.value = item
  editKeyNameInput.value = item.name
  editModalOpen.value = true
}

function handleSaveEditName() {
  const item = editingKey.value
  const name = editKeyNameInput.value.trim()
  if (!editModalOpen.value || !item || !name) return
  return save(
    () => systemApi.updateApiKeyName(keyOf(item), { name }),
    (_, unchanged) => {
      toast.success('API Key 备注名已更新')
      if (unchanged) editModalOpen.value = false
    },
    '更新备注失败',
  )
}

async function handleDeleteKey(item: ApiKeyItem) {
  if (isReadonly(item)) {
    toast.error('环境变量注入的 Key 为只读，无法在面板删除')
    return
  }
  const ok = await confirm({
    title: '吊销客户端 API Key',
    message: `确定要删除密钥「${item.name}」吗？删除后使用该 Key 的客户端将无法继续调用接口。`,
    confirmText: '确认删除',
    variant: 'danger',
  })
  if (ok) await save(
    () => systemApi.deleteApiKey(keyOf(item)),
    () => toast.success('API Key 已删除'),
    '删除失败',
  )
}
</script>

<template>
  <div class="surface-card rounded-2xl p-4 sm:p-5 space-y-4">
    <!-- Header -->
    <SettingsCardHeader
      title="客户端调用密钥 (Client API Keys)"
      :icon="Key"
    >
      <template #badge>
        <span
          v-if="!loading && !readError"
          class="rounded bg-slate-100 px-2 py-0.5 font-mono text-xs text-slate-600 tabular-nums"
        >
          {{ apiKeys.length }} 个密钥
        </span>
      </template>
      <template #description>
        同时适用于 Gemini (<code class="break-all font-mono">x-goog-api-key</code>)、OpenAI (<code class="font-mono">Bearer</code>) 与 Claude (<code class="font-mono">x-api-key</code>) 协议鉴权
      </template>
      <template #actions>
        <Button
          variant="primary"
          size="sm"
          @click="openCreateModal"
        >
          <Plus class="w-3.5 h-3.5" />
          <span>创建 API Key</span>
        </Button>
      </template>
    </SettingsCardHeader>

    <!-- Status Banner -->
    <p
      v-if="loading"
      role="status"
      class="text-sm text-slate-600"
    >
      {{ apiKeys.length ? '正在更新，暂时显示上次读取的列表。' : '正在读取客户端密钥…' }}
    </p>
    <p
      v-else-if="readError"
      role="alert"
      class="text-sm text-rose-700"
    >
      客户端密钥列表读取失败，请用顶部刷新按钮重试。
    </p>
    <div
      v-else-if="!apiKeys.length"
      class="p-3.5 bg-amber-50/70 border border-amber-200/80 rounded-lg text-xs text-amber-900 flex items-start gap-2.5"
    >
      <AlertTriangle class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
      <div>
        尚未配置客户端 API Key。
        {{ webPasswordSet ? '已设置管理密码，模型接口仍需鉴权。建议为客户端创建独立密钥。' : '请核对鉴权设置，建议先设置管理密码，再为客户端创建独立密钥。' }}
      </div>
    </div>

    <!-- Key List Table -->
    <div
      v-if="apiKeys.length"
      :ref="setKeyTable"
      class="overflow-x-auto border border-slate-200/80 rounded-lg"
    >
      <table class="w-full text-left border-collapse text-xs">
        <thead>
          <tr class="bg-slate-50 text-slate-500 text-[11px] uppercase tracking-wider font-semibold border-b border-slate-200/70">
            <th
              v-for="[label, style] in columns"
              :key="label"
              scope="col"
              :class="style"
            >
              {{ label }}
            </th>
          </tr>
        </thead>
        <tbody class="divide-y divide-slate-100">
          <tr
            v-for="item in apiKeys"
            :key="keyOf(item)"
            class="hover:bg-slate-50/60 transition-colors"
          >
            <!-- Name / Memo -->
            <td class="py-3 px-4">
              <div class="flex items-center gap-1.5 font-semibold text-slate-900">
                <span>{{ item.name }}</span>
                <span
                  v-if="isReadonly(item)"
                  class="px-1.5 py-0.5 text-[10px] font-normal bg-slate-100 text-slate-500 rounded"
                >只读</span>
                <button
                  v-if="!isReadonly(item)"
                  type="button"
                  class="text-slate-300 hover:text-slate-600 p-0.5 rounded cursor-pointer"
                  title="修改备注名"
                  @click="openEditModal(item)"
                >
                  <Edit2 class="w-3 h-3" />
                </button>
              </div>
            </td>

            <!-- Secret Key with Visibility -->
            <td class="py-3 px-4 font-mono">
              <div class="flex items-center gap-1.5">
                <span class="text-slate-800 bg-slate-50 px-2 py-0.5 rounded border border-slate-200/80">
                  {{ visibleKeys.has(keyOf(item)) ? item.key : maskKey(item.key) }}
                </span>

                <button
                  v-if="!isMasked(item)"
                  type="button"
                  class="text-slate-400 hover:text-slate-700 p-1 rounded hover:bg-slate-100 cursor-pointer"
                  :title="visibleKeys.has(keyOf(item)) ? '隐藏密钥' : '显示完整密钥'"
                  @click="toggleVisibility(keyOf(item))"
                >
                  <EyeOff
                    v-if="visibleKeys.has(keyOf(item))"
                    class="w-3.5 h-3.5"
                  />
                  <Eye
                    v-else
                    class="w-3.5 h-3.5"
                  />
                </button>

                <button
                  v-if="!isMasked(item)"
                  type="button"
                  class="text-slate-400 hover:text-brand-600 p-1 rounded hover:bg-brand-50 cursor-pointer"
                  title="复制密钥"
                  @click="handleCopy(item.key)"
                >
                  <Check
                    v-if="copied === item.key"
                    class="w-3.5 h-3.5 text-emerald-500"
                  />
                  <Copy
                    v-else
                    class="w-3.5 h-3.5"
                  />
                </button>
                <span
                  v-else
                  class="text-[10px] text-slate-400 font-sans"
                  title="未配置管理密码时密钥按脱敏展示，设置 AISTUDIO_WEB_PASSWORD 后可查看明文"
                >已脱敏</span>
              </div>
            </td>

            <!-- Created At -->
            <td class="py-3 px-4 text-slate-400 font-mono tabular-nums">
              <div>{{ item.created_at || '配置文件载入' }}</div>
              <div
                v-if="item.created_by_ip"
                class="text-[10px] text-slate-400/80"
                :title="`创建来源 IP：${item.created_by_ip}`"
              >
                IP: {{ item.created_by_ip }}
              </div>
            </td>

            <!-- Actions -->
            <td class="py-3 px-4 text-right">
              <button
                v-if="!isReadonly(item)"
                type="button"
                class="text-slate-400 hover:text-rose-600 p-1 rounded-md hover:bg-rose-50 transition-colors cursor-pointer"
                title="删除 API Key"
                :disabled="saving || loading"
                @click="handleDeleteKey(item)"
              >
                <Trash2 class="w-3.5 h-3.5" />
              </button>
              <span
                v-else
                class="text-[10px] text-slate-300"
              >—</span>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- Create Modal -->
    <Modal
      v-model="createModalOpen"
      max-width="sm"
      title="创建客户端 API Key"
      subtitle="生成的密钥可同时用于 Gemini、OpenAI 与 Claude 兼容接口"
    >
      <div class="space-y-3.5">
        <div class="space-y-1.5">
          <label class="block text-xs font-semibold text-slate-700">
            备注名称 / 客户端标识
          </label>
          <input
            v-model="newKeyName"
            type="text"
            placeholder="例如: claude-code、cursor-ide、prod-app"
            class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
            @compositionstart="draft.invalidate"
          >
        </div>

        <div class="space-y-1.5">
          <label class="block text-xs font-semibold text-slate-700">
            自定义密钥值 <span class="text-slate-400 font-normal">(留空自动生成随机 sk- 密钥)</span>
          </label>
          <input
            v-model="customKeyValue"
            type="text"
            placeholder="sk-..."
            class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs font-mono outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
            @compositionstart="draft.invalidate"
          >
        </div>
      </div>

      <template #footer>
        <Button
          variant="ghost"
          size="sm"
          @click="createModalOpen = false"
        >
          {{ saving ? '关闭' : '取消' }}
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="saving"
          @click="handleCreateKey"
        >
          <ShieldCheck class="w-3.5 h-3.5" />
          <span>确认创建</span>
        </Button>
      </template>
    </Modal>

    <!-- Edit Name Modal -->
    <Modal
      v-model="editModalOpen"
      max-width="sm"
      title="修改 API Key 备注名"
    >
      <div class="space-y-3">
        <div class="space-y-1.5">
          <label class="block text-xs font-semibold text-slate-700">
            备注名称
          </label>
          <input
            v-model="editKeyNameInput"
            type="text"
            class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
            @compositionstart="draft.invalidate"
          >
        </div>
      </div>

      <template #footer>
        <Button
          variant="ghost"
          size="sm"
          @click="editModalOpen = false"
        >
          {{ saving ? '关闭' : '取消' }}
        </Button>
        <Button
          variant="primary"
          size="sm"
          :disabled="!editKeyNameInput.trim()"
          :loading="saving"
          @click="handleSaveEditName"
        >
          保存修改
        </Button>
      </template>
    </Modal>
  </div>
</template>
