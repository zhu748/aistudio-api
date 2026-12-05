<script setup lang="ts">
import { onScopeDispose, ref, watch } from 'vue'
import { useLatest } from '@/composables/useLatest.ts'
import { useBundleFile } from './useBundleFile.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import { operationsApi, type ProxyCheck } from '@/api/operations.ts'
import Modal from '@/components/ui/Modal.vue'
import Button from '@/components/ui/Button.vue'
import ProxyInputField from '@/components/ui/ProxyInputField.vue'
import { Sparkles, FileText, Upload, FolderOpen, FileWarning, Loader2, CheckCircle2, PlugZap } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'

const props = defineProps<{
  modelValue: boolean
}>()

const emit = defineEmits<{
  'update:modelValue': [val: boolean]
}>()

const accountsStore = useAccountsStore()
const toast = useToastStore()

const importTabs = [
  { value: 'text', label: '文本粘贴导入', icon: FileText },
  { value: 'file', label: '文件批量导入', icon: Upload },
]

const activeTab = ref<'text' | 'file'>('text')

// Text paste state
const cookieInput = ref('')
const namePrefix = ref('')
const singleEmail = ref('')
const autoProbe = ref(true)
const proxyInput = ref('')

// v-model 尚未收到的输入也属于草稿：例如中文组词，或只选了代理协议、还没填地址。
const textPanel = ref<HTMLElement | null>(null)
const proxyPanel = ref<HTMLElement | null>(null)
type TextControl = HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement
type Fields = WeakMap<TextControl, string | boolean>
const controlValue = (field: TextControl) => 'checked' in field && field.type === 'checkbox'
  ? field.checked : field.value
function snapshot(panel: HTMLElement | null): Fields {
  return new WeakMap(Array.from(panel?.querySelectorAll<TextControl>('input, textarea, select') ?? [],
    (field) => [field, controlValue(field)] as const))
}
function changed(fields: Fields | undefined, field: TextControl) {
  return fields?.has(field) && fields.get(field) !== controlValue(field)
}
let submittedFields: Fields | undefined
let checkedFields: Fields | undefined

// Proxy connectivity test state（复用 /api/proxies/test，草稿地址不入库）
const testing = ref(false)
const checks = ref<ProxyCheck[]>([])
const checkOwner = useLatest()

// 诊断只属于本次打开的文本页和当前代理；换回相同地址也不能复用旧结果。
function resetCheck() {
  checkOwner.invalidate()
  checkedFields = undefined
  checks.value = []
  testing.value = false
}
watch([proxyInput, activeTab, () => props.modelValue], resetCheck, { flush: 'sync' })
onScopeDispose(resetCheck)

async function testProxy() {
  if (!props.modelValue || activeTab.value !== 'text' || testing.value) return
  const isCurrent = checkOwner.begin()
  checkedFields = snapshot(proxyPanel.value)
  const raw = proxyInput.value.trim()
  checks.value = []
  testing.value = true
  try {
    const result = await operationsApi.testProxy(raw ? { proxy_url: raw } : {})
    if (!isCurrent()) return
    checks.value = result.checks
    const failed = result.checks.filter((c) => !c.ok)
    if (failed.length) {
      toast.error(`代理连通性测试：${failed.length}/${result.checks.length} 项未通过`)
    } else {
      toast.success('代理连通性测试全部通过')
    }
  } catch (err) {
    if (isCurrent()) toast.error(errorMessage(err, '诊断失败'))
  } finally {
    if (isCurrent()) testing.value = false
  }
}

// File import state
const fileInputRef = ref<HTMLInputElement | null>(null)
const { selectedFile, localFilePath, filePayload, selectFile, clearSelectedFile } = useBundleFile()
const submitOwner = useLatest()

function onTextInput(event: Event) {
  const field = event.target as TextControl
  if (changed(checkedFields, field)) resetCheck()
  if (changed(submittedFields, field)) {
    submittedFields = undefined
    submitOwner.invalidate()
  }
}

function onFileChange(event: Event) {
  const input = fileInputRef.value
  if (!props.modelValue || activeTab.value !== 'file' || !input || event.target !== input) return
  const file = input.files?.[0]
  input.value = '' // 读取失败后重新选择同一个文件也能触发 change。
  selectFile(file)
}

function resetFileDraft() {
  clearSelectedFile()
  localFilePath.value = ''
}

function leaveModal() {
  submittedFields = undefined
  submitOwner.invalidate()
  resetFileDraft()
}
watch(() => props.modelValue, (open) => {
  if (!open) leaveModal()
}, { flush: 'sync' })
onScopeDispose(leaveModal)

function switchTab(tab: 'text' | 'file') {
  if (activeTab.value !== tab) {
    submittedFields = undefined
    submitOwner.invalidate()
  }
  activeTab.value = tab
  checks.value = []
}

async function handleSubmit() {
  if (!props.modelValue || accountsStore.importing) return
  const isCurrent = submitOwner.begin()
  if (activeTab.value === 'file') {
    // 按下确认时锁定来源；旧回执不能清除新选择或关闭重新打开的弹窗。
    const payload = filePayload.value
    if (!payload) return
    const ok = await accountsStore.importBundle(payload)
    if (ok && isCurrent() && filePayload.value === payload) {
      resetFileDraft()
      emit('update:modelValue', false)
    }
    return
  }

  const raw = cookieInput.value.trim()
  if (!raw) return

  const fields = snapshot(textPanel.value)
  submittedFields = fields
  const bundle = raw.startsWith('{') && (raw.includes('"accounts"') || raw.includes('"bundle"'))
  const proxy = proxyInput.value.trim() || undefined
  try {
    const ok = bundle
      ? await accountsStore.importBundle({ content: raw })
      : autoProbe.value
        ? await accountsStore.probeAndImport({
            cookies: raw,
            name_prefix: namePrefix.value.trim() || undefined,
            proxy_url: proxy,
          })
        : await accountsStore.importCookies({
            cookies: raw,
            name: namePrefix.value.trim() || undefined,
            email: singleEmail.value.trim() || undefined,
            proxy_url: proxy,
          })
    if (ok && isCurrent()) {
      cookieInput.value = ''
      namePrefix.value = ''
      singleEmail.value = ''
      if (!bundle) proxyInput.value = ''
      emit('update:modelValue', false)
    }
  } finally {
    if (submittedFields === fields) submittedFields = undefined
  }
}
</script>

<template>
  <Modal
    :model-value="modelValue"
    max-width="lg"
    title="导入 Google 账号凭据"
    subtitle="支持单条 Cookie 递归探测多登录身份 (u/0, u/1) 或 JSON 凭据包批量导入"
    @update:model-value="emit('update:modelValue', $event)"
  >
    <div class="space-y-4">
      <SegmentedControl
        :model-value="activeTab"
        :options="importTabs"
        container-class="flex items-center p-1 bg-slate-100 rounded-lg"
        item-class="flex-1 flex items-center justify-center gap-1.5 py-1.5 text-xs font-medium rounded-md transition-all cursor-pointer"
        @update:model-value="switchTab($event as 'text' | 'file')"
      />

      <!-- Mode: File Import -->
      <div
        v-if="activeTab === 'file'"
        class="space-y-4"
      >
        <div
          class="border border-dashed border-slate-300 hover:border-brand-500 bg-slate-50/70 hover:bg-brand-50/20 rounded-xl p-5 text-center transition-all cursor-pointer relative"
          @click="fileInputRef?.click()"
        >
          <input
            ref="fileInputRef"
            type="file"
            accept=".json,application/json"
            class="hidden"
            @change="onFileChange"
          >
          <div
            v-if="!selectedFile"
            class="flex flex-col items-center gap-2"
          >
            <div class="w-9 h-9 rounded-lg bg-slate-900 text-white flex items-center justify-center">
              <Upload class="w-4 h-4 text-brand-400" />
            </div>
            <div>
              <p class="text-xs font-semibold text-slate-800">
                点击选择凭据包文件 (.json)
              </p>
              <p class="text-[11px] text-slate-400 mt-0.5">
                支持批量账号凭据包 (.json) 或 Cookie JSON 数组。普通数组只导入一个账号，不自动探测邮箱、等级或其他登录身份。
              </p>
            </div>
          </div>

          <div
            v-else
            class="flex items-center justify-between bg-white p-3 rounded-lg border border-slate-200"
          >
            <div class="flex items-center gap-2.5 text-left">
              <div class="w-8 h-8 rounded-lg bg-slate-50 border border-slate-200 flex items-center justify-center">
                <Loader2
                  v-if="selectedFile.status === 'reading'"
                  class="w-4 h-4 animate-spin text-slate-500"
                />
                <FileWarning
                  v-else-if="selectedFile.status === 'failed'"
                  class="w-4 h-4 text-rose-600"
                />
                <CheckCircle2
                  v-else
                  class="w-4 h-4 text-emerald-600"
                />
              </div>
              <div>
                <p class="text-xs font-semibold text-slate-800 font-mono">
                  {{ selectedFile.name }}
                </p>
                <p class="text-[11px] text-slate-400 tabular-nums">
                  {{ (selectedFile.size / 1024).toFixed(1) }} KB
                  <span v-if="selectedFile.status === 'reading'">· 读取中…</span>
                  <span
                    v-else-if="selectedFile.status === 'failed'"
                    class="ml-1 text-rose-600"
                  >· {{ selectedFile.message }}</span>
                  <span
                    v-else-if="selectedFile.count !== null"
                    class="ml-1 text-brand-600 font-medium"
                  >· 识别到 {{ selectedFile.count }} 个账号</span>
                </p>
              </div>
            </div>
            <button
              type="button"
              class="text-xs text-slate-400 hover:text-rose-600 px-2 py-1 cursor-pointer"
              @click.stop="clearSelectedFile"
            >
              移除
            </button>
          </div>
        </div>

        <div class="space-y-1.5">
          <label class="text-xs font-semibold text-slate-700 flex items-center gap-1.5">
            <FolderOpen class="w-3.5 h-3.5 text-slate-400" />
            <span>或读取服务端 data/ 目录下的 JSON 文件</span>
          </label>
          <input
            v-model="localFilePath"
            :disabled="!!selectedFile"
            type="text"
            placeholder="data/aistudio_accounts.json"
            class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs font-mono outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
          >
          <p class="text-[11px] text-slate-400 leading-relaxed">
            <span v-if="selectedFile">移除所选文件后可改用服务端路径。</span>
            仅可读取服务端 <code class="font-mono">data/</code> 目录（或 <code class="font-mono">AISTUDIO_IMPORT_ROOTS</code> 白名单目录）下的 .json 文件。
          </p>
        </div>
      </div>

      <!-- Mode: Text Paste -->
      <div
        v-else
        ref="textPanel"
        class="space-y-3.5"
        @input="onTextInput"
        @change="onTextInput"
      >
        <div class="space-y-1.5">
          <label class="text-xs font-semibold text-slate-700 flex items-center justify-between">
            <span>Cookie 凭据内容</span>
            <span class="text-[11px] text-slate-400 font-normal">支持 JSON 数组、Netscape 或 Key=Value 格式</span>
          </label>
          <textarea
            v-model="cookieInput"
            rows="5"
            placeholder="[ { &quot;name&quot;: &quot;SAPISID&quot;, &quot;value&quot;: &quot;...&quot; }, ... ] 或&#10;SID=xxx; SSID=xxx; HSID=xxx; SAPISID=xxx; ..."
            class="w-full p-3 font-mono text-xs bg-slate-50 border border-slate-200 rounded-lg outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
          />
        </div>

        <div class="space-y-1.5">
          <label class="text-xs font-semibold text-slate-700 flex items-center justify-between">
            <span>独立出口代理 <span class="text-slate-400 font-normal">(可选)</span></span>
            <span class="text-[11px] text-slate-400 font-normal">粘贴自动识别类型，也可直接附在 Cookie 文本首尾</span>
          </label>
          <div class="flex flex-wrap gap-2 items-start">
            <div
              ref="proxyPanel"
              class="flex-1 min-w-56"
            >
              <ProxyInputField
                v-model="proxyInput"
                placeholder="socks5://user:pass@127.0.0.1:1080、127.0.0.1:7890 或 turn:host:3478"
              />
            </div>
            <Button
              size="sm"
              :loading="testing"
              title="先用该代理探测 Google 连通性与出口 IP，通过后再导入"
              @click="testProxy"
            >
              <PlugZap class="w-3.5 h-3.5" />
              <span>测试连通</span>
            </Button>
          </div>
          <div
            v-if="testing || checks.length"
            class="grid grid-cols-1 sm:grid-cols-3 gap-2"
          >
            <div
              v-for="check in checks"
              :key="check.name"
              class="rounded-lg border p-2.5 text-[11px] space-y-1"
              :class="check.ok ? 'border-emerald-200 bg-emerald-50' : 'border-rose-200 bg-rose-50'"
            >
              <p class="font-semibold">
                {{ check.name }} · {{ check.ok ? '通过' : '失败' }}
              </p>
              <p>
                {{ check.elapsed_ms }}ms <span v-if="check.status_code">· HTTP {{ check.status_code }}</span>
              </p>
              <p
                v-if="check.ip"
                class="font-mono"
              >
                {{ check.ip }}
              </p>
              <p
                v-if="check.error"
                class="break-all text-rose-700"
              >
                {{ check.error }}
              </p>
            </div>
            <p
              v-if="testing"
              class="col-span-full text-[11px] text-slate-400"
            >
              正在检测 Google 连通性与出口 IP…（留空则测试当前全局出口）
            </p>
          </div>
        </div>

        <!-- Auto Probe Toggle -->
        <label class="flex items-start gap-2.5 p-3 bg-brand-50/50 rounded-lg border border-brand-200/70 cursor-pointer select-none">
          <input
            v-model="autoProbe"
            type="checkbox"
            class="mt-0.5 rounded accent-brand-600 cursor-pointer"
          >
          <div class="flex-1 text-xs">
            <div class="font-semibold text-slate-900 flex items-center gap-1.5">
              <Sparkles class="w-3.5 h-3.5 text-brand-600" />
              <span>自动递归探测多身份子账号 (u/0, u/1, u/2…)</span>
            </div>
            <div class="text-slate-500 mt-0.5 text-[11px]">
              针对包含多个 Google 登录会话的 Cookie，自动探测全部有效子账号并独立建档。
            </div>
          </div>
        </label>

        <!-- Account Name / Email Inputs -->
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
          <div class="space-y-1.5">
            <label class="block text-xs font-semibold text-slate-700">
              名称前缀 <span class="text-slate-400 font-normal">(可选)</span>
            </label>
            <input
              v-model="namePrefix"
              type="text"
              placeholder="Google Account"
              class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
            >
          </div>

          <div
            v-if="!autoProbe"
            class="space-y-1.5"
          >
            <label class="block text-xs font-semibold text-slate-700">
              邮箱地址 <span class="text-slate-400 font-normal">(可选)</span>
            </label>
            <input
              v-model="singleEmail"
              type="email"
              placeholder="user@gmail.com"
              class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
            >
          </div>
        </div>
      </div>
    </div>

    <template #footer>
      <Button
        variant="ghost"
        size="sm"
        :disabled="accountsStore.importing"
        @click="emit('update:modelValue', false)"
      >
        取消
      </Button>
      <Button
        variant="primary"
        size="sm"
        :loading="accountsStore.importing"
        :disabled="activeTab === 'file' ? !filePayload : !cookieInput.trim()"
        @click="handleSubmit"
      >
        <span v-if="activeTab === 'file'">确认批量导入</span>
        <span v-else-if="autoProbe">探测并导入</span>
        <span v-else>导入 Cookie</span>
      </Button>
    </template>
  </Modal>
</template>
