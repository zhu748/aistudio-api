<script setup lang="ts">
import { systemApi } from '@/api/system.ts'
import Button from '@/components/ui/Button.vue'
import { useToastStore } from '@/stores/toast.ts'
import { useReconnectSettings } from './useReconnectSettings.ts'

const props = defineProps<{ visible: boolean }>()
const toast = useToastStore()
const { current, draft, busy, problem, unread, seconds, canSave, reload, save } =
  useReconnectSettings(() => props.visible, systemApi, () => toast.success('断线宽限期已保存，对新请求生效'))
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
        当前{{ current.source === 'default' ? '默认值' : current.source === 'env' ? '环境变量值' : '配置值' }}：{{ current.disconnect_grace_seconds }} 秒。
      </template>
      <span v-if="seconds === null">请输入 0 至 120 的整数。</span>
    </p>
    <div
      v-if="problem || unread"
      :role="problem ? 'alert' : 'status'"
      class="space-y-2 text-xs"
      :class="problem ? 'text-amber-800' : 'text-slate-600'"
    >
      <p>{{ problem || '尚未读取断线宽限期。' }}</p>
      <Button
        size="xs"
        :disabled="busy"
        @click="reload"
      >
        {{ current ? '读取最新宽限期并保留草稿' : '重试读取宽限期' }}
      </Button>
    </div>
  </section>
</template>
