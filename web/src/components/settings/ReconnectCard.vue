<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { ApiError } from '@/api/client.ts'
import { disconnectGraceInput } from './disconnectGraceInput.ts'
import { systemApi } from '@/api/system.ts'
import type { ReconnectConfig } from '@/types/system.ts'
import Button from '@/components/ui/Button.vue'
import { useToastStore } from '@/stores/toast.ts'
import { errorMessage } from '@/utils/errors.ts'

const toast = useToastStore()
const current = ref<ReconnectConfig | null>(null)
const draft = ref('')
const busy = ref(false)
const problem = ref('')
const revision = ref<string | null>(null)
let active = true
onScopeDispose(() => { active = false })
const seconds = computed(() => disconnectGraceInput(draft.value))
const canSave = computed(() => !!revision.value && !busy.value && seconds.value !== null && (
  current.value?.source === 'invalid' || seconds.value !== current.value?.disconnect_grace_seconds
))

function receive(data: ReconnectConfig, keepDraft: boolean) {
  current.value = data
  revision.value = data.base_revision
  if (!keepDraft) draft.value = String(data.disconnect_grace_seconds)
  problem.value = data.base_revision ? '' : '无法安全地只改这个字段，请在 config.yaml 原文中编辑。'
}

async function load(keepDraft = false) {
  if (busy.value) return
  busy.value = true
  try {
    const data = await systemApi.getReconnectConfig()
    if (active) receive(data, keepDraft)
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '未能读取断线宽限期')
    }
  } finally { busy.value = false }
}

async function save() {
  if (!canSave.value || seconds.value === null || !revision.value) return
  busy.value = true
  try {
    const data = await systemApi.updateReconnectConfig(seconds.value, revision.value)
    if (active) {
      receive(data, false)
      toast.success('断线宽限期已保存，对新请求生效')
    }
  } catch (err) {
    if (active) {
      if (err instanceof ApiError && err.status === 409) revision.value = null
      problem.value = errorMessage(err, '未能保存断线宽限期')
    }
  } finally { busy.value = false }
}

onMounted(() => { void load() })
</script>

<template>
  <section class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-3">
    <h3 class="font-semibold text-slate-900 text-sm">
      断线后保留生成
    </h3>
    <p class="text-xs text-slate-600">
      仅适用于主动启用续接的客户端。默认 30 秒，0 秒表示断线即取消。保存后只影响新请求，不改变进行中的生成，也不延长请求总时限。
    </p>
    <div class="flex flex-wrap items-center gap-2 text-xs">
      <label
        for="disconnect-grace"
        class="font-semibold text-slate-700"
      >断线宽限期（秒）</label>
      <input
        id="disconnect-grace"
        v-model="draft"
        type="text"
        inputmode="numeric"
        :disabled="busy || !current"
        :aria-invalid="!!current && seconds === null"
        class="w-20 px-3 py-1.5 border border-slate-200 rounded-lg font-mono"
      >
      <Button
        size="sm"
        variant="primary"
        :disabled="!canSave"
        @click="save"
      >
        保存宽限期
      </Button>
    </div>
    <p
      v-if="current"
      role="status"
      class="text-xs text-slate-600"
    >
      <template v-if="current.source === 'invalid'">
        配置中的值无效，当前不保留生成。请改为 0 至 120 的整数。
      </template>
      <template v-else>
        当前{{ current.source === 'default' ? '默认值' : '配置值' }}：{{ current.disconnect_grace_seconds }} 秒。
      </template>
      <span v-if="seconds === null">请输入 0 至 120 的整数。</span>
    </p>
    <div
      v-if="problem"
      role="alert"
      class="space-y-2 text-xs text-amber-800"
    >
      <p>{{ problem }}</p>
      <Button
        size="xs"
        :disabled="busy"
        @click="load(!!current)"
      >
        {{ current ? '读取最新宽限期并保留草稿' : '重试读取宽限期' }}
      </Button>
    </div>
  </section>
</template>
