<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref, shallowRef } from 'vue'
import { accountsApi } from '@/api/accounts.ts'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'
import type { PresetPreview } from '@/types'

const props = defineProps<{ presetId: string; ownsVisit: () => boolean }>()
const emit = defineEmits<{ close: [] }>()
const store = useAccountsStore()
const toast = useToastStore()
const session = getTokenGeneration()
const owner = new AbortController()
onScopeDispose(() => owner.abort())

const plan = shallowRef<PresetPreview>()
const issue = ref('')
const applying = computed(() => store.applyingPresetId !== null)
const changes = computed(() => plan.value && !plan.value.blocked &&
  (plan.value.enable_ids.length > 0 || plan.value.disable_ids.length > 0))

function failed(err: unknown, writing: boolean) {
  if (session !== getTokenGeneration()) return
  const api = err instanceof ApiError ? err : undefined
  let message = writing ? '未能确认应用结果，请重新预览并核对当前名单。' : '无法读取预览，请稍后重试。'
  if (api?.code === 'preset_not_found') {
    message = '预设方案不存在'
    void store.fetchPresets('fresh')
  } else if (api?.status === 404 || api?.status === 405) {
    message = '当前服务不支持预设预览和核对，请升级服务后再应用。'
  } else if (api && api.status >= 400 && api.status < 500 && api.message) message = api.message
  if (owner.signal.aborted) {
    if (writing) toast.error(message)
    return
  }
  plan.value = undefined
  issue.value = message
}

async function preview() {
  if (owner.signal.aborted || session !== getTokenGeneration()) return
  issue.value = ''
  try {
    const data = await accountsApi.previewPreset(props.presetId, owner.signal)
    if (!owner.signal.aborted && session === getTokenGeneration()) plan.value = data
  } catch (err) {
    if (!owner.signal.aborted) failed(err, false)
  }
}
onMounted(preview)

async function confirm() {
  if (!props.ownsVisit() || !plan.value || !changes.value || applying.value || owner.signal.aborted || session !== getTokenGeneration()) return
  try {
    const applied = await store.applyPreset(plan.value)
    if (applied && !owner.signal.aborted) emit('close')
  } catch (err) {
    failed(err, true)
  }
}
</script>

<template>
  <Modal
    :model-value="true"
    :can-restore-focus="ownsVisit"
    title="应用预设方案"
    subtitle="影响全部分组，不受当前筛选条件限制。"
    @close="emit('close')"
  >
    <p
      v-if="issue"
      role="alert"
      class="text-sm leading-6 text-amber-800 wrap-anywhere"
    >
      {{ issue }}
    </p>
    <div
      v-else-if="plan"
      class="space-y-3 text-sm leading-6 text-slate-700 wrap-anywhere"
    >
      <p class="font-semibold text-slate-900">
        {{ plan.preset_name }}
      </p>
      <div
        v-if="plan.missing_account_ids.length"
        class="rounded-lg bg-amber-50 p-2.5 text-amber-900"
      >
        方案中的 {{ plan.missing_account_ids.length }} 个账号已不存在：
        <p
          class="max-h-24 overflow-y-auto font-mono text-xs leading-5"
          tabindex="0"
        >
          {{ plan.missing_account_ids.join('、') }}
        </p>
      </div>
      <p
        v-if="plan.blocked"
        role="alert"
        class="text-amber-800"
      >
        没有匹配的账号，无法应用此方案。当前启用状态不变。
      </p>
      <template v-else>
        <p v-if="!changes">
          当前启用状态与方案一致，无需更改。
        </p>
        <p
          v-else-if="!plan.enabled_account_ids.length"
          role="alert"
          class="font-semibold text-rose-700"
        >
          应用后，所有分组都将没有启用的账号。
        </p>
        <div v-if="plan.enable_ids.length">
          <p class="font-semibold text-emerald-800">
            将启用 {{ plan.enable_ids.length }} 个账号
          </p>
          <p
            class="max-h-24 overflow-y-auto font-mono text-xs leading-5"
            tabindex="0"
          >
            {{ plan.enable_ids.join('、') }}
          </p>
        </div>
        <div v-if="plan.disable_ids.length">
          <p class="font-semibold text-rose-700">
            将停用 {{ plan.disable_ids.length }} 个账号
          </p>
          <p
            class="max-h-24 overflow-y-auto font-mono text-xs leading-5"
            tabindex="0"
          >
            {{ plan.disable_ids.join('、') }}
          </p>
        </div>
        <details v-if="plan.enabled_account_ids.length">
          <summary class="cursor-pointer text-brand-700">
            应用后共启用 {{ plan.enabled_account_ids.length }} 个账号
          </summary>
          <p
            class="mt-1 max-h-24 overflow-y-auto font-mono text-xs leading-5"
            tabindex="0"
          >
            {{ plan.enabled_account_ids.join('、') }}
          </p>
        </details>
      </template>
    </div>
    <p
      v-else
      role="status"
      class="text-sm text-slate-600"
    >
      正在核对账号名单…
    </p>

    <template #footer>
      <Button
        variant="ghost"
        size="sm"
        @click="emit('close')"
      >
        {{ applying ? '关闭' : '取消' }}
      </Button>
      <Button
        v-if="issue"
        size="sm"
        @click="preview"
      >
        重新预览
      </Button>
      <Button
        v-else-if="changes && plan"
        :variant="plan.enabled_account_ids.length ? 'primary' : 'danger'"
        :loading="applying"
        size="sm"
        @click="confirm"
      >
        {{ plan.enabled_account_ids.length ? '确认应用' : '确认全部停用' }}
      </Button>
    </template>
  </Modal>
</template>
