<script setup lang="ts">
import { computed, onScopeDispose, ref } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import { errorMessage } from '@/utils/errors.ts'
import type { AccountPreset } from '@/types'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'

const props = defineProps<{ preset: AccountPreset; fallbackFocus: HTMLElement | null; ownsVisit: () => boolean }>()
const emit = defineEmits<{ close: [] }>()
const store = useAccountsStore()
const toast = useToastStore()
const session = getTokenGeneration()
let closed = false
onScopeDispose(() => { closed = true })

const failure = ref('')
const pending = ref(false)
const issue = computed(() => failure.value || (!pending.value && store.presetDeleteIssue(props.preset)))
const selectors = computed(() => [
  { label: '账号 ID', values: props.preset.account_ids },
  { label: '分组', values: props.preset.target_groups },
  { label: '等级', values: props.preset.target_tiers },
].filter(row => row.values.length))

async function confirm() {
  if (!props.ownsVisit() || pending.value || issue.value || closed || session !== getTokenGeneration()) return
  pending.value = true
  try {
    const done = await store.deletePreset(props.preset)
    if (done && !closed) emit('close')
  } catch (err) {
    if (session !== getTokenGeneration()) return
    failure.value = errorMessage(err, '删除方案失败，请刷新列表后核对。')
    if (closed) toast.error(failure.value)
  } finally {
    pending.value = false
  }
}
</script>

<template>
  <Modal
    :model-value="true"
    :can-restore-focus="ownsVisit"
    title="删除预设方案"
    subtitle="只删除这份方案，不会删除账号或改变当前启用状态。"
    :fallback-focus="fallbackFocus"
    @close="emit('close')"
  >
    <div class="space-y-3 text-sm leading-6 text-slate-700 wrap-anywhere">
      <p
        v-if="issue"
        role="alert"
        class="text-amber-800"
      >
        {{ issue }}
      </p>
      <p
        v-else-if="pending"
        role="status"
      >
        正在删除并核对列表，关闭窗口不会撤回请求。
      </p>
      <div class="rounded-lg bg-slate-50 p-3">
        <p class="font-semibold text-slate-900 whitespace-pre-wrap">
          {{ preset.name }}
        </p>
        <p class="font-mono text-xs leading-5">
          方案 ID：{{ preset.id }}
        </p>
        <p
          v-if="preset.description"
          class="mt-1 max-h-24 overflow-y-auto whitespace-pre-wrap"
          tabindex="0"
        >
          备注：{{ preset.description }}
        </p>
      </div>
      <p>{{ preset.action === 'snapshot' ? '启用快照' : '方案类型：' + preset.action }}</p>
      <p v-if="preset.action === 'snapshot' && !preset.account_ids.length">
        空快照，未记录账号。
      </p>
      <div
        v-for="row in selectors"
        :key="row.label"
      >
        <p class="font-medium">
          已保存的{{ row.label }}（{{ row.values.length }}）
        </p>
        <p
          tabindex="0"
          class="max-h-24 overflow-y-auto whitespace-pre-wrap font-mono text-xs leading-5"
        >
          {{ row.values.join('、') }}
        </p>
      </div>
    </div>
    <template #footer>
      <Button
        variant="ghost"
        size="sm"
        @click="emit('close')"
      >
        {{ pending || issue ? '关闭' : '取消' }}
      </Button>
      <Button
        v-if="!issue"
        variant="danger"
        size="sm"
        :loading="pending"
        @click="confirm"
      >
        确认删除
      </Button>
    </template>
  </Modal>
</template>
