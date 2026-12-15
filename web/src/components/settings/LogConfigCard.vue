<script setup lang="ts">
import { computed, onScopeDispose, shallowRef, watch } from 'vue'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useLoggingWrites, type LoggingAction } from '@/stores/loggingWrites.ts'
import { systemApi } from '@/api/system.ts'
import { operationsApi } from '@/api/operations.ts'
import { useLoggingDraft } from './useLoggingDraft.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { SystemConfig } from '@/types/system.ts'
import SettingsCardHeader from './SettingsCardHeader.vue'
import Button from '@/components/ui/Button.vue'
import ConfigSelect from '@/components/config/ConfigSelect.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import ConfigInput from '@/components/config/ConfigInput.vue'
import {
  Activity,
  Save,
  Bug,
  Info,
  HardDrive,
  Folder,
  SlidersHorizontal,
  Terminal,
  Camera,
  Trash2,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const props = defineProps<{
  initialConfig: SystemConfig | null
  configLoading: boolean
  visible: boolean
  yamlWrites: number
}>()

const toast = useToastStore()
const draft = useLoggingDraft(props.initialConfig ?? {})
const { form, debugEnvActive, directoryInvalid, snapshotEdit } = draft
watch(() => props.initialConfig, cfg => { if (cfg) draft.receive(cfg) })

const session = getTokenGeneration()
let active = true
onScopeDispose(() => { active = false })
const current = () => active && session === getTokenGeneration()
const writes = useLoggingWrites()
const pending = computed(() => writes.pending?.session === session ? writes.pending.action : undefined)

// undefined: not yet read, null: failed. Never allow a clear based on a failed count.
const snapshotStats = shallowRef<Awaited<ReturnType<typeof operationsApi.upstreamSnapshotStats>> | null>()
const reads = useReadOwner()
const validCount = (n: unknown) => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0

async function loadSnapshotStats() {
  if (!current()) return refreshSuperseded
  const signal = reads.begin()
  if (!signal) return refreshSuperseded
  try {
    const stats = await operationsApi.upstreamSnapshotStats(signal)
    if (!current() || !reads.owns(signal)) return refreshSuperseded
    if (!validCount(stats?.success) || !validCount(stats.error) || !validCount(stats.bytes)) throw new Error('快照库存数据无效')
    snapshotStats.value = stats
    return true
  } catch {
    if (!current() || !reads.owns(signal)) return refreshSuperseded
    snapshotStats.value = null
    return false
  } finally {
    reads.finish(signal)
  }
}

// Start alongside the configuration GET. A toolbar refresh can join the
// count even before the form exists; a write or a failed first config cannot.
let reading: ReturnType<typeof loadSnapshotStats> | undefined
function refreshInventory() {
  if (reading) return reading
  if (!props.initialConfig) snapshotStats.value = undefined
  const task = loadSnapshotStats().finally(() => {
    if (reading === task) reading = undefined
  })
  reading = task
  return task
}
usePageRefresh(() => props.visible ? refreshInventory() : undefined)
const unavailable = computed(() => !props.initialConfig && !props.configLoading)
watch([() => props.visible, () => writes.inventoryRevision, () => props.yamlWrites, unavailable],
  ([visible, inventory, yaml, failed], [, previous, priorYaml]) => {
    // An early count that never reached the screen belongs only to this visit.
    const reset = failed || (!visible && !props.initialConfig) || inventory !== previous || yaml !== priorYaml
    if (reset) snapshotStats.value = undefined
    if (!visible || reset) {
      reading = undefined
      reads.cancel()
    }
    if (visible && !failed && !snapshotStats.value) void refreshInventory()
  }, { immediate: true })

const logLevels = [
  { value: 'DEBUG', label: '调试 (DEBUG)', description: '输出详细底层跟踪日志' },
  { value: 'INFO', label: '标准 (INFO)', description: '日常运行状态与请求记录' },
  { value: 'WARNING', label: '警告 (WARNING)', description: '仅输出告警与异常' },
  { value: 'ERROR', label: '错误 (ERROR)', description: '仅记录故障错误' },
]

function disabled(action: LoggingAction) {
  if (!props.initialConfig || pending.value) return true
  if (action === 'save') return directoryInvalid.value || !!snapshotEdit.value?.invalid
  const stats = snapshotStats.value
  return !(stats?.success || (action === 'all' && stats?.error))
}

async function handleWrite(action: LoggingAction) {
  if (!current() || disabled(action)) return
  const saving = action === 'save'

  let reconcile = false
  try {
    if (saving) {
      const changes = draft.beginSave()
      if (!changes) {
        toast.info('没有需要保存的修改')
        return
      }
      writes.pending = { session, action }
      const res = await systemApi.updateLoggingConfig(changes)
      if (res?.ok !== true || typeof res.log_level !== 'string' || !res.log_level.trim() ||
        typeof res.dump_dir !== 'string' ||
        typeof res.dump_requests !== 'boolean' || typeof res.dump_to_file !== 'boolean' ||
        typeof res.debug_env_active !== 'boolean' || !validCount(res.upstream_snapshot_keep) || res.upstream_snapshot_keep > 1000) {
        throw new Error('日志配置回执不完整')
      }
      if (current()) {
        draft.receive(res, true)
        toast.success('日志与转储配置已更新')
      }
    } else {
      writes.pending = { session, action }
      const res = await operationsApi.clearUpstreamSnapshots(action)
      if (res?.ok !== true || res.scope !== action || !validCount(res.removed?.success) || !validCount(res.removed.error)) {
        throw new Error('清理回执不完整')
      }
      if (current()) toast.success(
        `已清理快照：成功 ${res.removed.success} 条${action === 'all' ? `，错误 ${res.removed.error} 条` : ''}`,
      )
    }
    reconcile = true
  } catch (err) {
    // A lost reply can follow a committed change. Read back, never replay.
    reconcile = !!pending.value && (!(err instanceof ApiError) || err.status === 0 || err.status === 408 || err.status >= 500)
    if (current()) {
      if (reconcile) toast.warning(saving ? '未能确认保存结果，请核对日志配置' : '未能确认清理结果，请核对快照库存')
      else toast.error(errorMessage(err, saving ? '保存配置失败' : '清理快照失败'))
    }
  } finally {
    if (saving) draft.endSave()
    if (writes.pending?.session === session) writes.pending = null
    if (reconcile && session === getTokenGeneration()) {
      if (saving) writes.revision++
      writes.inventoryRevision++
    }
  }
}
</script>

<template>
  <div
    v-if="initialConfig"
    class="surface-card rounded-2xl p-4 sm:p-5 space-y-5"
  >
    <SettingsCardHeader
      title="日志输出与报文转储"
      description="保存客户端发给本程序的原始请求，并单独查看转换后的上游快照"
      :icon="Activity"
    >
      <template #badge>
        <span
          v-if="debugEnvActive"
          class="inline-flex items-center gap-1 rounded-md border border-emerald-200 bg-emerald-50 px-2 py-0.5 text-[11px] font-semibold text-emerald-700"
        >
          <Bug
            class="size-3"
            aria-hidden="true"
          />
          DEBUG 环境变量生效中
        </span>
      </template>
      <template #actions>
        <Button
          variant="primary"
          size="sm"
          :loading="pending === 'save'"
          :disabled="disabled('save')"
          @click="handleWrite('save')"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存日志配置</span>
        </Button>
      </template>
    </SettingsCardHeader>

    <!-- Env variable hint banner if DEBUG is active -->
    <div
      v-if="debugEnvActive"
      class="p-3 bg-sky-50/80 border border-sky-200/80 rounded-lg flex items-start gap-2.5 text-xs text-sky-900 leading-relaxed"
    >
      <Info class="w-4 h-4 text-sky-600 shrink-0 mt-0.5" />
      <div>
        <span class="font-semibold">DEBUG 环境变量提示：</span>
        环境变量已启用 DEBUG 日志和上游请求摘要。
      </div>
    </div>

    <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
      <!-- 1. Log Level Configuration -->
      <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl flex flex-col justify-between gap-2.5">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <SlidersHorizontal class="w-3.5 h-3.5 text-brand-600" />
          <span>全局日志等级</span>
        </div>
        <ConfigSelect
          :model-value="form.level"
          label="日志输出级别"
          :options="logLevels"
          @update:model-value="draft.edit('level', String($event || 'INFO'))"
        />
      </div>

      <!-- 2. Request Dump Toggle -->
      <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl flex flex-col justify-between gap-2.5">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <Terminal class="w-3.5 h-3.5 text-brand-600" />
          <span>实时终端调试</span>
        </div>
        <ConfigSwitch
          :model-value="form.dump_requests"
          label="记录上游请求摘要"
          description="记录上游状态、响应字节数和请求标识，便于按调用定位日志"
          @update:model-value="draft.edit('dump_requests', $event)"
        />
      </div>

      <!-- 3. Dump To File Switch -->
      <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl flex flex-col justify-between gap-2.5">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <HardDrive class="w-3.5 h-3.5 text-brand-600" />
          <span>报文持久化落盘</span>
        </div>
        <ConfigSwitch
          :model-value="form.dump_to_file"
          label="保存客户端原始请求"
          description="关闭时请求历史仅记录元数据；开启后保存脱敏后的客户端请求正文（上限 256 KiB）与上游扩展响应，可从请求详情查看和下载"
          @update:model-value="draft.edit('dump_to_file', $event)"
        />
      </div>

      <!-- 4. Dump Directory Input -->
      <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl flex flex-col justify-between gap-2.5">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <Folder class="w-3.5 h-3.5 text-brand-600" />
          <span>附加日志文件目录</span>
        </div>
        <ConfigInput
          id="settings-dump-dir"
          :model-value="form.dump_dir ?? ''"
          label="相对或绝对目录路径"
          :required="form.dump_dir !== undefined"
          :aria-invalid="directoryInvalid"
          aria-describedby="settings-dump-dir-hint"
          @update:model-value="draft.edit('dump_dir', String($event ?? ''))"
        />
        <div
          id="settings-dump-dir-hint"
          role="status"
          class="flex flex-wrap items-center gap-x-2 text-xs min-h-7"
          :class="directoryInvalid ? 'text-amber-800' : 'text-slate-600'"
        >
          <template v-if="directoryInvalid || form.dump_dir === undefined">
            {{ directoryInvalid ? '请输入目录' : '未设置' }}
            <Button
              size="xs"
              @click="draft.edit('dump_dir', 'dumps')"
            >
              填入 dumps
            </Button>
            <Button
              v-if="directoryInvalid"
              size="xs"
              aria-label="撤销目录修改"
              :disabled="pending === 'save'"
              @click="draft.undoDirectory"
            >
              撤销
            </Button>
          </template>
          <template v-else>
            模板默认值：dumps
          </template>
        </div>
      </div>
    </div>

    <!-- 5. Upstream Exchange Snapshots -->
    <div class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <Camera class="w-3.5 h-3.5 text-brand-600" />
          <span>上游交换快照（含 200 成功请求）</span>
        </div>
        <div class="flex items-center gap-2">
          <Button
            size="xs"
            variant="ghost"
            :loading="pending === 'success'"
            :disabled="disabled('success')"
            @click="handleWrite('success')"
          >
            <Trash2 class="w-3.5 h-3.5" />仅清成功
          </Button>
          <Button
            size="xs"
            variant="ghost"
            :loading="pending === 'all'"
            :disabled="disabled('all')"
            @click="handleWrite('all')"
          >
            <Trash2 class="w-3.5 h-3.5" />全部清理
          </Button>
        </div>
      </div>
      <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
        <div class="min-w-0 space-y-1.5">
          <ConfigInput
            id="settings-snapshot-keep"
            :model-value="snapshotEdit?.text ?? form.upstream_snapshot_keep"
            type="number"
            preserve-number-text
            label="成功快照保留条数"
            required
            min="0"
            max="1000"
            step="1"
            :aria-invalid="!!snapshotEdit?.invalid"
            aria-describedby="settings-snapshot-hint"
            @update:model-value="draft.inputSnapshotKeep"
          />
          <div
            id="settings-snapshot-hint"
            role="status"
            class="flex flex-wrap items-center gap-x-2 text-xs min-h-7"
            :class="snapshotEdit?.invalid ? 'text-amber-800' : 'text-slate-600'"
          >
            <template v-if="snapshotEdit?.cleared">
              请输入条数，或
              <Button
                size="xs"
                @click="draft.editSnapshotKeep(null)"
              >
                使用默认值 10
              </Button>
            </template>
            <template v-else>
              {{ snapshotEdit?.invalid ? '请输入 0 至 1000 的整数。' : '范围：0 至 1000 条。' }}
            </template>
          </div>
          <p class="text-xs leading-relaxed text-slate-600">
            保存后按生效值清理。设为 0 并生效后，将停止采集并清理当前目录的成功快照。错误快照另受文件数和保留天数限制，两类快照共享容量上限。
          </p>
        </div>
        <div class="text-[11px] text-slate-400 leading-relaxed self-end">
          <template v-if="snapshotStats">
            当前库存：成功 {{ snapshotStats.success }} 条 · 错误 {{ snapshotStats.error }} 条 · 占用
            {{ (snapshotStats.bytes / 1024).toFixed(1) }} KiB
          </template>
          <span
            v-else-if="snapshotStats === null"
            role="alert"
            class="text-rose-700"
          >快照库存读取失败，请用顶部刷新按钮重试。</span>
          <template v-else>
            正在获取快照库存…
          </template>
        </div>
      </div>
      <p class="text-[11px] text-slate-400 leading-relaxed">
        每次模型调用的实际线缆请求（URL、有序请求头、wire 请求体、响应头与响应样本）均落盘为快照，
        成功与失败都可在请求详情页查看/下载；凭据头仅保留长度，WAA proof 截断存储。
      </p>
    </div>
  </div>
</template>
