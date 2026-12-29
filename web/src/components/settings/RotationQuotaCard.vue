<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref, watch } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import type {
  QuotaResetInfo,
  RotatorConfigResponse,
  RotatorDriftItem,
  RotatorSettings,
  TierQuotaConfig,
  TierQuotaMatch,
  TierQuotaOverrideValue,
  UpdateRotatorConfigRequest,
  TierQuotaRule,
  TierQuotaTierConfig,
} from '@/types/system.ts'
import { usePolling } from '@/composables/usePolling.ts'
import { nextPacificMidnight } from '@/components/accounts/quotaReset.ts'
import { ApiError } from '@/api/client.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import { errorMessage } from '@/utils/errors.ts'
import {
  AlertTriangle,
  Clock,
  Gauge,
  Info,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  Trash2,
} from 'lucide-vue-next'

const props = defineProps<{
  visible?: boolean
  yamlWrites?: number
}>()

const emit = defineEmits<{ saved: [] }>()
const toast = useToastStore()
const { confirm } = useConfirm('visit')

const TIERS = ['Free', 'Plus', 'Pro_Trial', 'Pro', 'Ultra', 'Ultra_20X'] as const
const STRATEGIES: { value: string; label: string; desc: string }[] = [
  { value: 'sticky', label: '粘性 (sticky)', desc: '尽量固定单一健康账号直至达到阈值或限流' },
  { value: 'least_used', label: '均衡 (least_used)', desc: '优先选择当日消耗最低的健康账号' },
  { value: 'round_robin', label: '轮询 (round_robin)', desc: '每次调用按账号顺序轮换' },
]

const matchKeys = ['exact', 'prefixes', 'contains'] as const
type MatchMode = keyof TierQuotaMatch | 'glob' | 'combined'

interface EditableRule {
  id: number
  key: string
  matchMode: MatchMode
  fields: Record<Exclude<MatchMode, 'combined'>, string>
  original?: TierQuotaRule
  dailyLimit: number
  dailyTokenLimit: number | ''
}

interface EditableTier {
  defaultLimit: number
  defaultTokenLimit: number | ''
  rules: EditableRule[]
}

interface EditableOverride {
  id: number
  model: string
  isComplex: boolean
  scalarLimit: number
  rawJson: string
}

let nextLocalId = 1
const busy = ref(false)
const problem = ref('')
const revision = ref<string | null>(null)
const loaded = ref(false)
const drift = ref<RotatorDriftItem[]>([])
const resetInfo = ref<QuotaResetInfo | null>(null)
const defaultQuotas = ref<TierQuotaConfig | null>(null)

const syncRotator = ref(true)
const syncQuotas = ref(true)
const preserveOverrides = ref(true)

const activeTier = ref<string>('Free')
const rotatorDraft = ref<RotatorSettings>(makeDefaultRotator())
const thresholdPercent = ref(80)
const tiersDraft = ref<Record<string, EditableTier>>({})
const overridesDraft = ref<EditableOverride[]>([])
const originalQuotas = ref<TierQuotaConfig>({})
const baselineTiers = ref<Record<string, string>>({})
const baselineOverrides = ref('')
const baselineRotator = ref('')

let active = true
useSettingsCardReady(() => loaded.value ? true : problem.value ? false : undefined)
onScopeDispose(() => { active = false })

function makeDefaultRotator(): RotatorSettings {
  return {
    max_retries: 5,
    strategy: 'sticky',
    stickiness_bonus: 2000,
    stickiness_threshold: 0.8,
    drip_penalty: 500,
    tier_weights: {
      Free: 0,
      Plus: 0.5,
      Pro_Trial: 0.75,
      Pro: 1,
      Ultra: 2,
      Ultra_20X: 3,
    },
    cooldowns: {
      rate_limited_short: 60,
      rate_limited_drip: 300,
      rate_limited_drip_extended: 600,
    },
  }
}

function parseTierObject(rawTier: TierQuotaTierConfig | undefined): EditableTier {
  const out: EditableTier = {
    defaultLimit: typeof rawTier?.default_limit === 'number' && rawTier.default_limit > 0 ? rawTier.default_limit : 20,
    defaultTokenLimit: typeof rawTier?.default_token_limit === 'number' && rawTier.default_token_limit > 0 ? rawTier.default_token_limit : '',
    rules: [],
  }
  if (!rawTier || typeof rawTier !== 'object') return out
  for (const [rk, val] of Object.entries(rawTier)) {
    if (rk === 'default_limit' || rk === 'default_token_limit') continue
    if (!val || typeof val !== 'object') continue
    const rule = val as TierQuotaRule
    const match = rule.match
    const fields = { exact: '', prefixes: '', contains: '', glob: '' }
    let matchMode: MatchMode = 'contains'
    if (typeof match === 'string') {
      matchMode = 'glob'
      fields.glob = match
    } else if (match && typeof match === 'object') {
      const modes = matchKeys.filter(k => Array.isArray(match[k]) && match[k].length > 0)
      for (const k of modes) fields[k] = match[k]?.join(', ') ?? ''
      matchMode = modes.length > 1 ? 'combined' : modes[0] ?? 'contains'
    }
    out.rules.push({
      id: nextLocalId++,
      key: rk,
      matchMode,
      fields,
      original: rule,
      dailyLimit: typeof rule.daily_limit === 'number' && rule.daily_limit > 0 ? rule.daily_limit : 20,
      dailyTokenLimit: typeof rule.daily_token_limit === 'number' && rule.daily_token_limit > 0 ? rule.daily_token_limit : '',
    })
  }
  return out
}

function serializeRotator(): RotatorSettings {
  const r = rotatorDraft.value
  return {
    ...r,
    stickiness_threshold: thresholdPercent.value === r.stickiness_threshold * 100
      ? r.stickiness_threshold : thresholdPercent.value / 100,
  }
}

function visibleFields(mode: MatchMode): readonly Exclude<MatchMode, 'combined'>[] {
  return mode === 'combined' ? matchKeys : [mode]
}

function matchFor(rule: EditableRule): TierQuotaRule['match'] {
  if (rule.matchMode === 'glob') return rule.fields.glob.trim()
  const match: TierQuotaMatch = {}
  const original = rule.original?.match
  for (const key of matchKeys) {
    if (rule.matchMode !== 'combined' && rule.matchMode !== key) continue
    const text = rule.fields[key]
    const before = typeof original === 'object' && original?.[key]
    // A comma may be part of an existing literal. Split only edited lists.
    const values = Array.isArray(before) && text === before.join(', ')
      ? before : text.split(/[,，\n]/).map(s => s.trim()).filter(Boolean)
    if (values.length) match[key] = values
  }
  return match
}

function tierChanged(tier: string) {
  return JSON.stringify(tiersDraft.value[tier]) !== baselineTiers.value[tier]
}

const overridesChanged = computed(() => JSON.stringify(overridesDraft.value) !== baselineOverrides.value)
const quotaChanged = computed(() => overridesChanged.value || TIERS.some(tierChanged))
const rotatorChanged = computed(() => JSON.stringify([rotatorDraft.value, thresholdPercent.value]) !== baselineRotator.value)

function serializeQuotas(): TierQuotaConfig {
  const out: Record<string, unknown> = { ...originalQuotas.value }
  for (const tier of TIERS) {
    if (!tierChanged(tier)) continue
    const draft = tiersDraft.value[tier]
    const tierObj: Record<string, unknown> = Object.create(null)
    tierObj.default_limit = draft.defaultLimit
    if (draft.defaultTokenLimit !== '') tierObj.default_token_limit = draft.defaultTokenLimit
    for (const rule of draft.rules) {
      const entry: TierQuotaRule = {
        ...rule.original,
        match: matchFor(rule),
        daily_limit: rule.dailyLimit,
      }
      if (rule.dailyTokenLimit !== '') entry.daily_token_limit = rule.dailyTokenLimit
      else delete entry.daily_token_limit
      tierObj[rule.key.trim()] = entry
    }
    const key = Object.keys(out).find(k => k.toLowerCase() === tier.toLowerCase()) ?? tier
    out[key] = tierObj
  }
  if (overridesChanged.value) {
    const overrides: Record<string, TierQuotaOverrideValue> = Object.create(null)
    for (const ov of overridesDraft.value) {
      overrides[ov.model.trim()] = ov.isComplex ? JSON.parse(ov.rawJson) : ov.scalarLimit
    }
    const key = Object.keys(out).find(k => k.toLowerCase() === 'overrides') ?? 'overrides'
    if (Object.keys(overrides).length) out[key] = overrides
    else delete out[key]
  }
  return out as TierQuotaConfig
}

function accept(res: RotatorConfigResponse) {
  if (typeof res?.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(res.yaml_revision)) {
    throw new Error('未能安全读取调度与配额配置版本，请检查 config.yaml 原文后重试')
  }
  revision.value = res.yaml_revision
  drift.value = Array.isArray(res.drift) ? res.drift : []
  resetInfo.value = res.reset_info ?? null
  defaultQuotas.value = res.defaults?.tier_quotas ?? null

  const r = res.rotator || makeDefaultRotator()
  const weights: Record<string, number> = { ...makeDefaultRotator().tier_weights }
  if (r.tier_weights && typeof r.tier_weights === 'object') {
    for (const [k, v] of Object.entries(r.tier_weights)) {
      const canonical = TIERS.find(t => t.toLowerCase() === k.toLowerCase()) || k
      weights[canonical] = Number(v)
    }
  }
  rotatorDraft.value = {
    max_retries: Number(r.max_retries ?? 5),
    strategy: r.strategy || 'sticky',
    stickiness_bonus: Number(r.stickiness_bonus ?? 2000),
    stickiness_threshold: Number(r.stickiness_threshold ?? 0.8),
    drip_penalty: Number(r.drip_penalty ?? 500),
    tier_weights: weights,
    cooldowns: {
      ...makeDefaultRotator().cooldowns,
      ...(r.cooldowns || {}),
    },
  }
  thresholdPercent.value = rotatorDraft.value.stickiness_threshold * 100

  const nextTiers: Record<string, EditableTier> = {}
  const nextOverrides: EditableOverride[] = []
  const rawTQ = res.tier_quotas && typeof res.tier_quotas === 'object' ? res.tier_quotas : {}
  for (const t of TIERS) {
    const matchedKey = Object.keys(rawTQ).find(k => k.toLowerCase() === t.toLowerCase())
    nextTiers[t] = parseTierObject(matchedKey ? rawTQ[matchedKey] as TierQuotaTierConfig : undefined)
  }
  for (const [k, v] of Object.entries(rawTQ)) {
    if (k.toLowerCase() === 'overrides') {
      if (v && typeof v === 'object') {
        for (const [model, mv] of Object.entries(v as Record<string, TierQuotaOverrideValue>)) {
          if (typeof mv === 'number') {
            nextOverrides.push({ id: nextLocalId++, model, isComplex: false, scalarLimit: mv, rawJson: '' })
          } else {
            nextOverrides.push({ id: nextLocalId++, model, isComplex: true, scalarLimit: 20, rawJson: JSON.stringify(mv) })
          }
        }
      }
    }
  }
  tiersDraft.value = nextTiers
  originalQuotas.value = rawTQ
  overridesDraft.value = nextOverrides
  baselineTiers.value = Object.fromEntries(TIERS.map(t => [t, JSON.stringify(nextTiers[t])]))
  baselineOverrides.value = JSON.stringify(nextOverrides)
  baselineRotator.value = JSON.stringify([rotatorDraft.value, thresholdPercent.value])
  loaded.value = true
  problem.value = ''
}

const currentTierDraft = computed(() => tiersDraft.value[activeTier.value])
const editable = computed(() => !!revision.value && !busy.value)
const dirty = computed(() => loaded.value && (rotatorChanged.value || quotaChanged.value))
const canSave = computed(() => editable.value && dirty.value)

const clock = ref(Date.now())
usePolling(() => { clock.value = Date.now() }, 30_000)
const resetDisplay = computed(() => {
  const info = resetInfo.value
  if (!info?.next_reset_at) return ''
  try {
    const now = clock.value
    const fromServer = Date.parse(info.next_reset_at)
    const midnight = fromServer > now ? fromServer : nextPacificMidnight(now)
    if (!Number.isFinite(midnight)) return '—'
    const dt = new Date(midnight)
    const localText = dt.toLocaleString('zh-CN', { hour12: false, month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
    const secs = Math.floor((midnight - now) / 1000)
    const hrs = Math.floor(secs / 3600)
    const mins = Math.floor((secs % 3600) / 60)
    return `${localText}（约 ${hrs} 小时 ${mins} 分钟后）`
  } catch {
    return info.next_reset_at
  }
})

async function loadConfig() {
  if (!active || busy.value) return
  if (dirty.value && !await confirm({ title: '重新读取配置', message: '重新读取会丢弃当前未保存的调度与配额修改。', confirmText: '丢弃并读取' })) return
  if (!active || busy.value) return
  busy.value = true
  try {
    const res = await systemApi.getRotatorConfig()
    if (active) accept(res)
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '获取调度策略与参考配额配置失败')
    }
  } finally {
    busy.value = false
  }
}

function addRule() {
  const t = currentTierDraft.value
  if (!t || !editable.value) return
  t.rules.push({
    id: nextLocalId++,
    key: `custom_rule_${t.rules.length + 1}`,
    matchMode: 'contains',
    fields: { exact: '', prefixes: '', contains: '', glob: '' },
    dailyLimit: 50,
    dailyTokenLimit: '',
  })
}

function removeRule(id: number) {
  const t = currentTierDraft.value
  if (!t || !editable.value) return
  t.rules = t.rules.filter(r => r.id !== id)
}

function resetCurrentTierToDefault() {
  if (!editable.value || !defaultQuotas.value) return
  const defTier = defaultQuotas.value[activeTier.value] as TierQuotaTierConfig | undefined
  if (!defTier) return
  tiersDraft.value[activeTier.value] = parseTierObject(defTier)
  toast.info(`已将 ${activeTier.value} 档位草稿恢复为推荐默认值（点击保存后生效）`)
}

function addOverride() {
  if (!editable.value) return
  overridesDraft.value.push({
    id: nextLocalId++,
    model: '',
    isComplex: false,
    scalarLimit: 100,
    rawJson: '',
  })
}

function removeOverride(id: number) {
  if (!editable.value) return
  overridesDraft.value = overridesDraft.value.filter(o => o.id !== id)
}

function validateRotator(): string {
  const r = rotatorDraft.value
  if (!Number.isInteger(r.max_retries) || r.max_retries < 1 || r.max_retries > 20)
    return '最大重试次数必须是 1–20 的整数'
  if (!Number.isFinite(r.stickiness_bonus) || r.stickiness_bonus < 0 || r.stickiness_bonus > 1_000_000)
    return '粘性加分必须在 0–1000000 之间'
  if (!Number.isFinite(thresholdPercent.value) || thresholdPercent.value < 0 || thresholdPercent.value > 100)
    return '切号阈值必须在 0%–100% 之间'
  if (!Number.isFinite(r.drip_penalty) || r.drip_penalty < 0 || r.drip_penalty > 1_000_000)
    return '滴流惩罚分必须在 0–1000000 之间'
  for (const [k, v] of Object.entries(r.cooldowns)) {
    if (!Number.isInteger(v) || v < 1 || v > 86400) return `冷却时长 ${k} 必须是 1–86400 秒的整数`
  }
  for (const [k, v] of Object.entries(r.tier_weights)) {
    if (!Number.isFinite(v) || v < -100 || v > 100) return `${k} 权重必须在 -100–100 之间`
  }
  return ''
}

function validLimit(n: number) {
  return Number.isInteger(n) && n >= 1 && n <= 1_000_000
}

function validTokenLimit(n: number | '') {
  return n === '' || (Number.isSafeInteger(n) && n >= 0)
}

function validateQuotas(): string {
  for (const tier of TIERS) {
    if (!tierChanged(tier)) continue
    const draft = tiersDraft.value[tier]
    if (!validLimit(draft.defaultLimit)) return `${tier} 兜底请求上限必须是 1–1000000 的整数`
    if (!validTokenLimit(draft.defaultTokenLimit)) return `${tier} 兜底 Token 上限必须为非负整数`
    const seenKeys = new Set(['default_limit', 'default_token_limit'])
    for (const rule of draft.rules) {
      const key = rule.key.trim()
      if (!key) return `${tier} 档位存在空规则名`
      if (seenKeys.has(key)) return `${tier} 规则名「${key}」重复或已被保留`
      seenKeys.add(key)
      const match = matchFor(rule)
      if (!match || !Object.keys(match).length) return `${tier} 规则「${key}」至少需要一个匹配关键字`
      if (!validLimit(rule.dailyLimit)) return `${tier} 规则「${key}」每日请求上限必须是 1–1000000 的整数`
      if (!validTokenLimit(rule.dailyTokenLimit)) return `${tier} 规则「${key}」每日 Token 上限必须为非负整数`
    }
  }
  const models = new Set<string>()
  for (const ov of overridesDraft.value) {
    const model = ov.model.trim().toLowerCase()
    if (!model) return '模型覆盖列表中存在空模型名'
    if (models.has(model)) return `模型覆盖「${ov.model}」重复，请合并后保存`
    models.add(model)
    if (ov.isComplex) {
      try {
        JSON.parse(ov.rawJson)
      } catch {
        return `模型覆盖「${ov.model}」的 JSON 格式无效`
      }
    } else if (!validLimit(ov.scalarLimit)) {
      return `模型覆盖「${ov.model}」的每日上限必须是 1–1000000 的整数`
    }
  }
  return ''
}

async function handleSave() {
  if (!active || !canSave.value || !revision.value) return
  const error = (rotatorChanged.value && validateRotator()) || (quotaChanged.value && validateQuotas())
  if (error) {
    toast.error(error)
    return
  }
  const payload: UpdateRotatorConfigRequest = { base_revision: revision.value }
  if (rotatorChanged.value) payload.rotator = serializeRotator()
  if (quotaChanged.value) payload.tier_quotas = serializeQuotas()
  busy.value = true
  try {
    const res = await systemApi.updateRotatorConfig(payload)
    if (active) {
      accept(res)
      emit('saved')
      toast.success('调度策略与参考配额表已保存并即时生效')
    }
  } catch (err) {
    if (active) {
      if (err instanceof ApiError && err.status === 400) {
        toast.error(err.message)
        return
      }
      revision.value = null
      problem.value = errorMessage(err, '未能确认保存结果，请重新读取最新配置')
    }
  } finally {
    busy.value = false
  }
}

async function handleSyncDefaults() {
  if (!active || !revision.value || busy.value) return
  if (dirty.value && !await confirm({ title: '同步推荐默认值', message: '同步后会重新载入配置，当前所有未保存的修改都会丢失。', confirmText: '丢弃并同步' })) return
  if (!active || busy.value || !revision.value) return
  if (!syncRotator.value && !syncQuotas.value) {
    toast.error('请至少勾选一项要同步的配置')
    return
  }
  busy.value = true
  try {
    const res = await systemApi.syncRotatorDefaults({
      base_revision: revision.value,
      sync_rotator: syncRotator.value,
      sync_quotas: syncQuotas.value,
      preserve_overrides: preserveOverrides.value,
    })
    if (active) {
      accept(res)
      emit('saved')
      toast.success('已安全同步推荐默认值（已保留 API Keys 及其他用户配置）')
    }
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '同步默认配置失败，请重新读取最新配置')
    }
  } finally {
    busy.value = false
  }
}

function tierRuleCount(tier: string): number {
  return tiersDraft.value[tier]?.rules.length ?? 0
}

watch(() => props.yamlWrites, (next, prev) => {
  if (next !== prev && props.visible && !dirty.value) {
    void loadConfig()
  }
})

onMounted(() => { void loadConfig() })
</script>

<template>
  <div class="space-y-4">
    <!-- Top Header & Reset Bar -->
    <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-4">
      <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
        <div class="flex items-center gap-2.5">
          <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
            <Gauge class="w-4 h-4" />
          </div>
          <div>
            <h3 class="font-semibold text-slate-900 text-sm">
              调度策略与参考配额表
            </h3>
            <p class="text-[11px] text-slate-500 mt-0.5">
              可视化管理粘性切号阈值、权重、冷却时长与各订阅档位每日软配额（写入 config.yaml 即时生效）
            </p>
          </div>
        </div>
        <div class="flex items-center gap-2">
          <Button
            size="sm"
            :disabled="busy"
            @click="loadConfig()"
          >
            <RefreshCw class="w-3.5 h-3.5" />
            <span>重新读取</span>
          </Button>
          <Button
            variant="primary"
            size="sm"
            :loading="busy"
            :disabled="!canSave"
            @click="handleSave"
          >
            <Save class="w-3.5 h-3.5" />
            <span>保存调度与配额</span>
          </Button>
        </div>
      </div>

      <div
        v-if="resetDisplay"
        class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-slate-200/80 bg-slate-50/70 px-3 py-2 text-xs text-slate-600"
      >
        <span class="inline-flex items-center gap-1.5">
          <Clock class="w-3.5 h-3.5 text-brand-600 shrink-0" />
          <span>每日软配额重置时间：<strong class="font-mono text-slate-800">America/Los_Angeles</strong> 午夜（本地时间 <strong class="font-mono text-slate-800">{{ resetDisplay }}</strong>）</span>
        </span>
        <span
          v-if="dirty"
          class="text-[11px] font-medium text-amber-700"
        >有未保存修改</span>
      </div>

      <div
        v-if="problem"
        role="alert"
        class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900"
      >
        <p>{{ problem }}</p>
        <Button
          size="xs"
          :disabled="busy"
          @click="loadConfig()"
        >
          重试读取配置
        </Button>
      </div>

      <!-- Drift Alert Banner -->
      <div
        v-if="drift.length > 0 && loaded"
        class="rounded-xl border border-amber-300 bg-amber-50/90 p-4 space-y-3 text-xs text-amber-950"
      >
        <div class="flex items-start gap-2">
          <AlertTriangle class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
          <div class="space-y-1 min-w-0">
            <p class="font-semibold text-amber-900">
              检测到当前持久化 config.yaml 与新版推荐默认配置存在 {{ drift.length }} 处差异（常见于线上自动更新镜像后保留了旧数据目录）
            </p>
            <ul class="list-disc pl-4 space-y-0.5 text-[11px] text-amber-900/90">
              <li
                v-for="item in drift"
                :key="item.path"
              >
                <code class="font-mono text-[10px] bg-white/70 px-1 py-0.5 rounded">{{ item.path }}</code>
                {{ item.message }}
              </li>
            </ul>
          </div>
        </div>
        <div class="flex flex-wrap items-center justify-between gap-3 pt-2 border-t border-amber-200/80">
          <div class="flex flex-wrap items-center gap-3 text-[11px]">
            <label class="inline-flex items-center gap-1.5 cursor-pointer">
              <input
                v-model="syncRotator"
                type="checkbox"
                class="rounded border-amber-400"
              >
              <span>同步调度策略 (rotator)</span>
            </label>
            <label class="inline-flex items-center gap-1.5 cursor-pointer">
              <input
                v-model="syncQuotas"
                type="checkbox"
                class="rounded border-amber-400"
              >
              <span>同步参考配额表 (tier_quotas)</span>
            </label>
            <label class="inline-flex items-center gap-1.5 cursor-pointer">
              <input
                v-model="preserveOverrides"
                type="checkbox"
                :disabled="!syncQuotas"
                class="rounded border-amber-400"
              >
              <span>保留已有 overrides</span>
            </label>
          </div>
          <Button
            variant="primary"
            size="sm"
            :loading="busy"
            :disabled="!editable || (!syncRotator && !syncQuotas)"
            @click="handleSyncDefaults"
          >
            <RotateCcw class="w-3.5 h-3.5" />
            <span>一键同步推荐默认值</span>
          </Button>
        </div>
        <p class="text-[11px] text-amber-800/90">
          同步仅更新勾选的段（并补充缺失的 <code class="font-mono text-[10px]">nano-banana</code> 匹配项），不会修改 <code class="font-mono text-[10px]">api_keys</code>、<code class="font-mono text-[10px]">compat</code>、<code class="font-mono text-[10px]">meow_wrap</code>、<code class="font-mono text-[10px]">enhancements</code> 或 <code class="font-mono text-[10px]">logging</code>。
        </p>
      </div>
    </div>

    <!-- Rotator Strategy Section -->
    <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-4">
      <div class="border-b border-slate-100 pb-3">
        <h4 class="text-sm font-semibold text-slate-900">
          账号调度策略 (rotator)
        </h4>
        <p class="text-[11px] text-slate-500 mt-0.5">
          健康粘性策略下，推荐保持 <code class="font-mono">stickiness_bonus = 2000</code>、<code class="font-mono">stickiness_threshold = 80%</code>；滴流模式需连续 3 次干净成功后自动恢复粘性。
        </p>
      </div>

      <div class="grid grid-cols-1 md:grid-cols-3 gap-2">
        <button
          v-for="s in STRATEGIES"
          :key="s.value"
          type="button"
          :disabled="!editable"
          class="rounded-xl border px-3 py-2.5 text-left transition-colors cursor-pointer disabled:opacity-60"
          :class="rotatorDraft.strategy === s.value
            ? 'border-brand-500 bg-brand-50/70 text-brand-900'
            : 'border-slate-200 bg-slate-50/50 text-slate-700 hover:border-slate-300'"
          @click="rotatorDraft.strategy = s.value"
        >
          <div class="text-xs font-semibold">
            {{ s.label }}
          </div>
          <div class="text-[11px] text-slate-500 mt-0.5">
            {{ s.desc }}
          </div>
        </button>
      </div>

      <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3">
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">粘性加分 (stickiness_bonus)</span>
          <input
            v-model.number="rotatorDraft.stickiness_bonus"
            type="number"
            min="0"
            step="100"
            :disabled="!editable"
            class="w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
          >
        </label>
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">提前切号阈值 (%)</span>
          <input
            v-model.number="thresholdPercent"
            type="number"
            min="0"
            max="100"
            step="5"
            :disabled="!editable"
            class="w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
          >
        </label>
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">滴流惩罚分 (drip_penalty)</span>
          <input
            v-model.number="rotatorDraft.drip_penalty"
            type="number"
            min="0"
            step="50"
            :disabled="!editable"
            class="w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
          >
        </label>
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">最大重试次数 (max_retries)</span>
          <input
            v-model.number="rotatorDraft.max_retries"
            type="number"
            min="1"
            max="20"
            step="1"
            :disabled="!editable"
            class="w-full rounded-lg border border-slate-200 px-2.5 py-1.5 text-xs font-mono"
          >
        </label>
      </div>

      <div class="grid grid-cols-1 lg:grid-cols-2 gap-4 pt-1">
        <div class="rounded-xl border border-slate-200/80 bg-slate-50/60 p-3.5 space-y-2.5">
          <div class="text-xs font-semibold text-slate-800">
            订阅层级权重 (tier_weights · 越低越优先)
          </div>
          <div class="grid grid-cols-2 sm:grid-cols-3 gap-2.5">
            <label
              v-for="tier in TIERS"
              :key="tier"
              class="block text-[11px] text-slate-600 space-y-1"
            >
              <span class="font-mono font-medium text-slate-700">{{ tier }}</span>
              <input
                v-model.number="rotatorDraft.tier_weights[tier]"
                type="number"
                step="0.25"
                :disabled="!editable"
                class="w-full rounded-lg border border-slate-200 bg-white px-2 py-1 text-xs font-mono"
              >
            </label>
          </div>
        </div>

        <div class="rounded-xl border border-slate-200/80 bg-slate-50/60 p-3.5 space-y-2.5">
          <div class="text-xs font-semibold text-slate-800">
            429 冷却时长 (cooldowns · 秒)
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-3 gap-2.5">
            <label class="block text-[11px] text-slate-600 space-y-1">
              <span>短冷却 (short)</span>
              <input
                v-model.number="rotatorDraft.cooldowns.rate_limited_short"
                type="number"
                min="1"
                max="86400"
                :disabled="!editable"
                class="w-full rounded-lg border border-slate-200 bg-white px-2 py-1 text-xs font-mono"
              >
            </label>
            <label class="block text-[11px] text-slate-600 space-y-1">
              <span>滴流冷却 (drip)</span>
              <input
                v-model.number="rotatorDraft.cooldowns.rate_limited_drip"
                type="number"
                min="1"
                max="86400"
                :disabled="!editable"
                class="w-full rounded-lg border border-slate-200 bg-white px-2 py-1 text-xs font-mono"
              >
            </label>
            <label class="block text-[11px] text-slate-600 space-y-1">
              <span>延长滴流 (extended)</span>
              <input
                v-model.number="rotatorDraft.cooldowns.rate_limited_drip_extended"
                type="number"
                min="1"
                max="86400"
                :disabled="!editable"
                class="w-full rounded-lg border border-slate-200 bg-white px-2 py-1 text-xs font-mono"
              >
            </label>
          </div>
        </div>
      </div>
    </div>

    <!-- Tier Quotas Section -->
    <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-4">
      <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-2 border-b border-slate-100 pb-3">
        <div>
          <h4 class="text-sm font-semibold text-slate-900">
            参考配额表 (tier_quotas)
          </h4>
          <p class="text-[11px] text-slate-500 mt-0.5 flex items-center gap-1">
            <Info class="w-3.5 h-3.5 text-slate-400 shrink-0" />
            <span>网关本地软配额参考值，用于 80% 提前切号和进度条展示，非 Google 上游实时剩余额度。</span>
          </p>
        </div>
        <Button
          size="xs"
          :disabled="!editable || !defaultQuotas"
          @click="resetCurrentTierToDefault"
        >
          <RotateCcw class="w-3 h-3" />
          <span>恢复 {{ activeTier }} 默认</span>
        </Button>
      </div>

      <!-- Tier selector -->
      <div class="flex flex-wrap gap-1.5">
        <button
          v-for="tier in TIERS"
          :key="tier"
          type="button"
          class="px-2.5 py-1.5 rounded-lg text-xs font-mono font-semibold border transition-colors cursor-pointer"
          :class="activeTier === tier
            ? 'border-brand-500 bg-brand-50 text-brand-700'
            : 'border-slate-200 bg-slate-50 text-slate-600 hover:bg-slate-100'"
          @click="activeTier = tier"
        >
          {{ tier }}
          <span class="ml-1 text-[10px] font-normal opacity-75">({{ tierRuleCount(tier) }})</span>
        </button>
      </div>

      <div
        v-if="currentTierDraft"
        class="space-y-3"
      >
        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 rounded-xl border border-slate-200/80 bg-slate-50/70 p-3">
          <label class="block text-xs text-slate-700 space-y-1">
            <span class="font-medium">{{ activeTier }} 兜底请求上限 (default_limit)</span>
            <input
              v-model.number="currentTierDraft.defaultLimit"
              type="number"
              min="1"
              :disabled="!editable"
              class="w-full rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs font-mono"
            >
          </label>
          <label class="block text-xs text-slate-700 space-y-1">
            <span class="font-medium">{{ activeTier }} 兜底 Token 上限（可选，留空不限）</span>
            <input
              v-model="currentTierDraft.defaultTokenLimit"
              type="number"
              min="0"
              placeholder="留空不限制"
              :disabled="!editable"
              class="w-full rounded-lg border border-slate-200 bg-white px-2.5 py-1.5 text-xs font-mono"
            >
          </label>
        </div>

        <div class="overflow-x-auto rounded-xl border border-slate-200/90">
          <table class="min-w-full divide-y divide-slate-200 text-xs">
            <thead class="bg-slate-50 text-slate-600">
              <tr>
                <th class="px-3 py-2 text-left font-medium">
                  规则名
                </th>
                <th class="px-3 py-2 text-left font-medium">
                  匹配方式
                </th>
                <th class="px-3 py-2 text-left font-medium">
                  匹配关键字（逗号分隔）
                </th>
                <th class="px-3 py-2 text-left font-medium w-28">
                  每日请求上限
                </th>
                <th class="px-3 py-2 text-left font-medium w-36">
                  每日 Token 上限
                </th>
                <th class="px-3 py-2 text-right font-medium w-14">
                  操作
                </th>
              </tr>
            </thead>
            <tbody class="divide-y divide-slate-100 bg-white">
              <tr
                v-for="rule in currentTierDraft.rules"
                :key="rule.id"
              >
                <td class="px-2.5 py-2">
                  <input
                    v-model="rule.key"
                    type="text"
                    :disabled="!editable"
                    class="w-36 rounded border border-slate-200 px-2 py-1 font-mono text-[11px]"
                  >
                </td>
                <td class="px-2.5 py-2">
                  <select
                    v-model="rule.matchMode"
                    :disabled="!editable"
                    class="rounded border border-slate-200 bg-white px-2 py-1 text-[11px] font-mono"
                  >
                    <option value="contains">
                      contains
                    </option>
                    <option value="prefixes">
                      prefixes
                    </option>
                    <option value="exact">
                      exact
                    </option>
                    <option value="glob">
                      glob
                    </option>
                    <option value="combined">
                      组合匹配
                    </option>
                  </select>
                </td>
                <td class="px-2.5 py-2">
                  <label
                    v-for="field in visibleFields(rule.matchMode)"
                    :key="field"
                    class="flex items-center gap-1 py-0.5"
                  >
                    <span
                      v-if="rule.matchMode === 'combined'"
                      class="w-14 shrink-0 text-slate-500"
                    >{{ field }}</span>
                    <input
                      v-model="rule.fields[field]"
                      type="text"
                      :aria-label="rule.key + ' ' + field"
                      :disabled="!editable"
                      :placeholder="field === 'glob' ? '如 gemini-*-flash' : '多个关键字用逗号分隔'"
                      class="w-full min-w-44 rounded border border-slate-200 px-2 py-1 font-mono text-[11px]"
                    >
                  </label>
                </td>
                <td class="px-2.5 py-2">
                  <input
                    v-model.number="rule.dailyLimit"
                    type="number"
                    min="1"
                    :disabled="!editable"
                    class="w-24 rounded border border-slate-200 px-2 py-1 font-mono text-[11px]"
                  >
                </td>
                <td class="px-2.5 py-2">
                  <input
                    v-model="rule.dailyTokenLimit"
                    type="number"
                    min="0"
                    placeholder="不限"
                    :disabled="!editable"
                    class="w-32 rounded border border-slate-200 px-2 py-1 font-mono text-[11px]"
                  >
                </td>
                <td class="px-2.5 py-2 text-right">
                  <button
                    type="button"
                    :disabled="!editable"
                    class="p-1 rounded text-slate-400 hover:text-rose-600 hover:bg-rose-50 cursor-pointer disabled:opacity-40"
                    title="删除规则"
                    @click="removeRule(rule.id)"
                  >
                    <Trash2 class="w-3.5 h-3.5" />
                  </button>
                </td>
              </tr>
              <tr v-if="!currentTierDraft.rules.length">
                <td
                  colspan="6"
                  class="px-3 py-4 text-center text-slate-400"
                >
                  当前档位暂无规则，将回退至 default_limit ({{ currentTierDraft.defaultLimit }})
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <Button
          size="xs"
          :disabled="!editable"
          @click="addRule"
        >
          <Plus class="w-3.5 h-3.5" />
          <span>为 {{ activeTier }} 添加规则</span>
        </Button>
      </div>

      <!-- Overrides section -->
      <div class="pt-4 border-t border-slate-100 space-y-2.5">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h5 class="text-xs font-semibold text-slate-800">
              单模型覆盖 (tier_quotas.overrides · 最高优先级)
            </h5>
            <p class="text-[11px] text-slate-500">
              同步推荐默认时默认保留此处配置，例如可将 <code class="font-mono">gemini-helium</code> 直接覆盖为 <code class="font-mono">100</code>。
            </p>
          </div>
          <Button
            size="xs"
            :disabled="!editable"
            @click="addOverride"
          >
            <Plus class="w-3.5 h-3.5" />
            <span>添加模型覆盖</span>
          </Button>
        </div>

        <div
          v-if="overridesDraft.length"
          class="space-y-2"
        >
          <div
            v-for="ov in overridesDraft"
            :key="ov.id"
            class="flex flex-wrap items-center gap-2 rounded-lg border border-slate-200/80 bg-slate-50/60 p-2.5 text-xs"
          >
            <input
              v-model="ov.model"
              type="text"
              placeholder="模型名，如 gemini-helium"
              :disabled="!editable"
              class="min-w-44 flex-1 rounded border border-slate-200 bg-white px-2 py-1 font-mono text-[11px]"
            >
            <template v-if="ov.isComplex">
              <input
                v-model="ov.rawJson"
                type="text"
                :disabled="!editable"
                class="min-w-52 flex-1 rounded border border-slate-200 bg-white px-2 py-1 font-mono text-[11px]"
              >
            </template>
            <template v-else>
              <label class="inline-flex items-center gap-1.5 text-[11px] text-slate-600">
                <span>每日上限</span>
                <input
                  v-model.number="ov.scalarLimit"
                  type="number"
                  min="1"
                  :disabled="!editable"
                  class="w-24 rounded border border-slate-200 bg-white px-2 py-1 font-mono text-[11px]"
                >
              </label>
            </template>
            <button
              type="button"
              :disabled="!editable"
              class="p-1 rounded text-slate-400 hover:text-rose-600 hover:bg-rose-50 cursor-pointer disabled:opacity-40"
              title="删除覆盖"
              @click="removeOverride(ov.id)"
            >
              <Trash2 class="w-3.5 h-3.5" />
            </button>
          </div>
        </div>
        <p
          v-else
          class="text-[11px] text-slate-400"
        >
          当前无单模型覆盖规则。
        </p>
      </div>
    </div>
  </div>
</template>
