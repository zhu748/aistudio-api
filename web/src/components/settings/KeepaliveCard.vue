<script setup lang="ts">
import { computed } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import SettingsCardHeader from './SettingsCardHeader.vue'
import Button from '@/components/ui/Button.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import {
  HeartPulse,
  Save,
  Info,
  ShieldAlert,
  ExternalLink,
} from 'lucide-vue-next'
import { useKeepaliveSettings } from './useKeepaliveSettings.ts'

const props = defineProps<{ visible: boolean; yamlRevision?: string | null }>()
const emit = defineEmits<{ saved: [] }>()
const toast = useToastStore()
const {
  current, draft, comparing, problem, busy, pending, seconds, revisionReady, canSave, canKeep, reload, save,
} = useKeepaliveSettings(
  () => props.visible, systemApi, ({ url }) => {
    emit('saved')
    toast.success(url ? '保活配置已保存并生效' : '保活配置已保存（URL 为空，保活任务已停止）')
  },
  () => props.yamlRevision,
)

useSettingsCardReady(() => current.value ? true : problem.value ? false : undefined)
const editingDisabled = computed(() => !current.value || busy.value)
const envOverrides = computed(() => current.value?.env_overrides || {})
const runtimeOverrideActive = computed(() => current.value?.runtime_override_active)
const showStored = computed(() => comparing.value || !!problem.value || runtimeOverrideActive.value)
const urlInjected = computed(() => 'url' in envOverrides.value)
const intervalInjected = computed(() => 'interval' in envOverrides.value)
const allowPrivateInjected = computed(() => 'allow_private' in envOverrides.value)
const hasEnvOverride = computed(() => Object.keys(envOverrides.value).length > 0)
const yamlValues = computed(() => current.value && {
  url: current.value.yaml_url ?? current.value.url,
  interval: current.value.yaml_interval ?? current.value.interval,
  allow_private: current.value.yaml_allow_private ?? current.value.allow_private,
})

const intervalHint = computed(() => {
  if (seconds.value === undefined) return '请输入 5 至 86400 的整数。'
  if (seconds.value < 30) return '间隔较短，出站请求较频繁'
  if (seconds.value > 600) return '间隔较长，防冻结效果可能不足'
  return ''
})
</script>

<template>
  <div class="surface-card rounded-2xl p-4 sm:p-5 space-y-5">
    <!-- Card Header -->
    <SettingsCardHeader
      title="出站保活 (Outbound Keepalive)"
      description="定期 GET 目标 URL 防免费托管平台冻结闲置实例；URL 留空则不启动"
      :icon="HeartPulse"
    >
      <template #actions>
        <span
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-semibold border"
          :class="current?.running
            ? 'bg-emerald-50 text-emerald-700 border-emerald-200'
            : 'bg-slate-50 text-slate-500 border-slate-200'"
        >
          <HeartPulse class="w-3 h-3" />
          {{ current ? (current.running ? '运行中' : '未运行') : '状态未读取' }}
        </span>
        <Button
          variant="primary"
          size="sm"
          :loading="busy"
          :disabled="!canSave"
          @click="save"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存并生效</span>
        </Button>
      </template>
    </SettingsCardHeader>

    <p
      v-if="pending && !busy"
      role="status"
      class="text-xs text-slate-600"
    >
      上次保存尚未结束。可以编辑，核对最新保活配置后再保存。
    </p>
    <div
      v-if="!busy && (problem || !current || comparing)"
      role="status"
      class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900"
    >
      <p v-if="problem">
        {{ problem }} {{ current && !revisionReady ? '已保留表单，请先重新读取。' : '' }}
      </p>
      <p v-else-if="comparing">
        已读取最新保活配置。只保留你改动的字段，请核对后再保存。
      </p>
      <p v-else>
        尚未读取保活配置，无法保存。
      </p>
      <dl
        v-if="current && (comparing || !revisionReady)"
        class="space-y-1 break-all"
      >
        <div>
          <dt class="inline font-semibold">
            最近读取的保活地址：
          </dt>
          <dd class="inline">
            {{ current.url || '（空）' }}
          </dd>
        </div>
        <div>
          <dt class="inline font-semibold">
            最近读取的间隔：
          </dt>
          <dd class="inline">
            {{ current.interval }}s
          </dd>
        </div>
        <div>
          <dt class="inline font-semibold">
            最近读取的私网选项：
          </dt>
          <dd class="inline">
            {{ current.allow_private ? '允许' : '不允许' }}
          </dd>
        </div>
      </dl>
      <div class="flex flex-wrap gap-2">
        <Button
          v-if="canKeep && problem && !revisionReady"
          size="xs"
          :disabled="pending"
          @click="reload(true)"
        >
          保留草稿并读取最新值
        </Button>
        <Button
          v-if="!revisionReady"
          size="xs"
          :disabled="pending"
          @click="reload()"
        >
          {{ yamlValues ? '载入最新表单值并替换草稿' : '重试读取保活配置' }}
        </Button>
      </div>
    </div>

    <!-- Env Injection Notice -->
    <div
      v-if="hasEnvOverride"
      class="p-3 bg-amber-50/80 border border-amber-200/80 rounded-lg flex items-start gap-2.5 text-xs text-amber-900 leading-relaxed"
    >
      <ShieldAlert class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
      <div>
        检测到环境变量注入（{{
          Object.values(envOverrides).join(' / ')
        }}）：表单已预填环境变量值，直接修改并保存即可在本次运行中覆盖环境变量。
      </div>
    </div>

    <!-- Runtime Override Notice -->
    <div
      v-if="runtimeOverrideActive"
      class="p-3 bg-sky-50/80 border border-sky-200/80 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed"
    >
      <Info class="w-4 h-4 text-sky-600 shrink-0 mt-0.5" />
      <div>
        面板保存的值正在覆盖环境变量 / 配置文件生效。<span v-if="hasEnvOverride">服务重启后将回退环境变量值（{{ Object.values(envOverrides).join(' / ') }}）；</span><span v-else>服务重启后将回退配置文件默认值；</span>再次保存可随时更新覆盖值。
      </div>
    </div>

    <!-- Usage Hint -->
    <div class="p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed">
      <Info class="w-4 h-4 text-brand-600 shrink-0 mt-0.5" />
      <div>
        典型用法：Render / HuggingFace Space 等免费平台会冻结闲置实例，填本服务自身的
        <code class="font-mono px-1 py-0.5 rounded bg-white border border-brand-200/70 text-brand-700">https://&lt;域名&gt;/healthz</code>
        地址定期自我唤醒。保存后立即按新配置重启保活任务，无需重启服务。
      </div>
    </div>

    <!-- URL Input -->
    <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-2.5">
      <label
        for="settings-keepalive-url"
        class="text-xs font-semibold text-slate-700 flex items-center gap-1.5 flex-wrap"
      >
        <ExternalLink class="w-3.5 h-3.5 text-brand-600" />
        <span>保活目标 URL（http/https，留空 = 不启动）</span>
        <span
          v-if="urlInjected"
          class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[10px] font-semibold bg-amber-100 text-amber-800 border border-amber-300/70"
        >环境变量注入</span>
      </label>
      <input
        id="settings-keepalive-url"
        v-model="draft.url"
        :disabled="editingDisabled"
        type="text"
        placeholder="https://your-app.onrender.com/healthz"
        class="w-full px-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
        :class="urlInjected ? 'border-amber-300' : ''"
      >
      <p
        v-if="(showStored || urlInjected) && yamlValues && yamlValues.url !== draft.url"
        class="text-[11px] text-slate-400"
      >
        配置文件落盘值：<code class="font-mono">{{ yamlValues.url || '（空）' }}</code>（保存后将被面板值覆盖）
      </p>
    </div>

    <!-- Interval Input -->
    <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-2.5">
      <div class="flex items-center justify-between gap-3 flex-wrap">
        <label
          for="settings-keepalive-interval"
          class="text-xs font-semibold text-slate-700 flex items-center gap-1.5"
        >
          <span>请求间隔（秒）</span>
          <span
            v-if="intervalInjected"
            class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[10px] font-semibold bg-amber-100 text-amber-800 border border-amber-300/70"
          >环境变量注入</span>
        </label>
        <span
          v-if="seconds !== undefined"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-mono tabular-nums font-semibold bg-brand-50 text-brand-700 border border-brand-200/70"
        >
          {{ seconds }}s
        </span>
      </div>
      <input
        id="settings-keepalive-interval"
        :value="draft.interval"
        :aria-invalid="seconds === undefined"
        :aria-describedby="intervalHint ? 'settings-keepalive-interval-hint' : undefined"
        required
        :disabled="editingDisabled"
        type="number"
        min="5"
        max="86400"
        step="1"
        class="w-full px-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono tabular-nums focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
        :class="intervalInjected ? 'border-amber-300' : ''"
        @input="draft.interval = ($event.target as HTMLInputElement).value"
      >
      <p
        v-if="intervalHint"
        id="settings-keepalive-interval-hint"
        class="text-xs"
        :class="seconds === undefined ? 'text-amber-800' : 'text-slate-600'"
      >
        {{ intervalHint }}
      </p>
      <p
        v-if="(showStored || intervalInjected) && yamlValues && yamlValues.interval !== seconds"
        class="text-[11px] text-slate-400"
      >
        配置文件落盘值：<code class="font-mono">{{ yamlValues.interval }}s</code>（保存后将被面板值覆盖）
      </p>
    </div>

    <!-- Private Target Switch -->
    <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl">
      <div class="flex items-center gap-2 flex-wrap">
        <ConfigSwitch
          :model-value="draft.allow_private"
          :disabled="editingDisabled"
          label="允许私网 / 环回目标"
          description="保活目标为 127.0.0.1 / 内网地址时需开启（默认拒绝，防被劫持会话探测内网）"
          @update:model-value="draft.allow_private = $event"
        />
        <span
          v-if="allowPrivateInjected"
          class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[10px] font-semibold bg-amber-100 text-amber-800 border border-amber-300/70"
        >环境变量注入</span>
      </div>
      <p
        v-if="(showStored || allowPrivateInjected) && yamlValues && yamlValues.allow_private !== draft.allow_private"
        class="mt-2 text-[11px] text-slate-400"
      >
        配置文件落盘值：{{ yamlValues.allow_private ? '允许' : '不允许' }}（保存后将被面板值覆盖）
      </p>
    </div>
  </div>
</template>
