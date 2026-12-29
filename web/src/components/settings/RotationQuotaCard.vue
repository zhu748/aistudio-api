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
  TierQuotaRule,
  TierQuotaTierConfig,
} from '@/types/system.ts'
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

const TIERS = ['Free', 'Plus', 'Pro_Trial', 'Pro', 'Ultra', 'Ultra_20X'] as const
const WEIGHT_TIERS = ['Free', 'Plus', 'Pro_Trial', 'Pro', 'Ultra', 'Ultra_20X'] as const
const STRATEGIES: { value: string; label: string; desc: string }[] = [
  { value: 'sticky', label: '粘性 (sticky)', desc: '尽量固定单一健康账号直至达到阈值或限流' },
  { value: 'least_used', label: '均衡 (least_used)', desc: '优先选择当日消耗最低的健康账号' },
  { value: 'round_robin', label: '轮询 (round_robin)', desc: '每次调用按账号顺序轮换' },
]

interface EditableRule {
  id: number
  key: string
  matchMode: 'contains' | 'prefixes' | 'exact' | 'glob'
  matchText: string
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
const defaultRotator = ref<RotatorSettings | null>(null)
const defaultQuotas = ref<TierQuotaConfig | null>(null)

const syncRotator = ref(true)
const syncQuotas = ref(true)
const preserveOverrides = ref(true)

const activeTier = ref<string>('Free')
const rotatorDraft = ref<RotatorSettings>(makeDefaultRotator())
const thresholdPercent = ref(80)
const tiersDraft = ref<Record<string, EditableTier>>({})
const overridesDraft = ref<EditableOverride[]>([])
const extraQuotaKeys = ref<Record<string, unknown>>({})
const baselineSnapshot = ref('')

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
    let matchMode: EditableRule['matchMode'] = 'contains'
    let matchText = ''
    if (typeof rule.match === 'string') {
      matchMode = 'glob'
      matchText = rule.match
    } else if (rule.match && typeof rule.match === 'object') {
      const m = rule.match as TierQuotaMatch
      if (Array.isArray(m.exact) && m.exact.length > 0) {
        matchMode = 'exact'
        matchText = m.exact.join(', ')
      } else if (Array.isArray(m.prefixes) && m.prefixes.length > 0) {
        matchMode = 'prefixes'
        matchText = m.prefixes.join(', ')
      } else if (Array.isArray(m.contains) && m.contains.length > 0) {
        matchMode = 'contains'
        matchText = m.contains.join(', ')
      }
    }
    out.rules.push({
      id: nextLocalId++,
      key: rk,
      matchMode,
      matchText,
      dailyLimit: typeof rule.daily_limit === 'number' && rule.daily_limit > 0 ? rule.daily_limit : 20,
      dailyTokenLimit: typeof rule.daily_token_limit === 'number' && rule.daily_token_limit > 0 ? rule.daily_token_limit : '',
    })
  }
  return out
}

function serializeRotator(): RotatorSettings {
  const weights: Record<string, number> = {}
  for (const tier of WEIGHT_TIERS) {
    const val = Number(rotatorDraft.value.tier_weights[tier] ?? 0)
    weights[tier] = Number.isFinite(val) ? val : 0
  }
  for (const [k, v] of Object.entries(rotatorDraft.value.tier_weights)) {
    if (!(k in weights)) {
      const num = Number(v)
      if (Number.isFinite(num)) weights[k] = num
    }
  }
  return {
    max_retries: Math.round(Number(rotatorDraft.value.max_retries)),
    strategy: rotatorDraft.value.strategy || 'sticky',
    stickiness_bonus: Number(rotatorDraft.value.stickiness_bonus),
    stickiness_threshold: Math.round(Number(thresholdPercent.value) * 100) / 10000,
    drip_penalty: Number(rotatorDraft.value.drip_penalty),
    tier_weights: weights,
    cooldowns: {
      ...rotatorDraft.value.cooldowns,
      rate_limited_short: Math.round(Number(rotatorDraft.value.cooldowns.rate_limited_short)),
      rate_limited_drip: Math.round(Number(rotatorDraft.value.cooldowns.rate_limited_drip)),
      rate_limited_drip_extended: Math.round(Number(rotatorDraft.value.cooldowns.rate_limited_drip_extended)),
    },
  }
}

function serializeQuotas(): TierQuotaConfig {
  const out: Record<string, unknown> = { ...extraQuotaKeys.value }
  for (const tier of Object.keys(tiersDraft.value)) {
    const tDraft = tiersDraft.value[tier]
    if (!tDraft) continue
    const tierObj: Record<string, unknown> = {
      default_limit: Math.round(Number(tDraft.defaultLimit)),
    }
    if (tDraft.defaultTokenLimit !== '' && Number(tDraft.defaultTokenLimit) > 0) {
      tierObj.default_token_limit = Math.round(Number(tDraft.defaultTokenLimit))
    }
    for (const rule of tDraft.rules) {
      const rKey = rule.key.trim()
      if (!rKey) continue
      const tokens = rule.matchText.split(/[,，\n]/).map(s => s.trim()).filter(Boolean)
      const matchObj = rule.matchMode === 'glob'
        ? rule.matchText.trim()
        : { [rule.matchMode]: tokens }
      const rEntry: Record<string, unknown> = {
        match: matchObj,
        daily_limit: Math.round(Number(rule.dailyLimit)),
      }
      if (rule.dailyTokenLimit !== '' && Number(rule.dailyTokenLimit) > 0) {
        rEntry.daily_token_limit = Math.round(Number(rule.dailyTokenLimit))
      }
      tierObj[rKey] = rEntry
    }
    out[tier] = tierObj
  }
  const overrides: Record<string, TierQuotaOverrideValue> = {}
  for (const ov of overridesDraft.value) {
    const model = ov.model.trim()
    if (!model) continue
    if (ov.isComplex) {
      overrides[model] = JSON.parse(ov.rawJson) as TierQuotaOverrideValue
    } else {
      overrides[model] = Math.round(Number(ov.scalarLimit))
    }
  }
  if (Object.keys(overrides).length > 0) {
    out.overrides = overrides
  }
  return out as TierQuotaConfig
}

function safeSnapshot(): string {
  try {
    return JSON.stringify({ rotator: serializeRotator(), tier_quotas: serializeQuotas() })
  } catch {
    return ''
  }
}

function accept(res: RotatorConfigResponse) {
  if (typeof res?.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(res.yaml_revision)) {
    throw new Error('未能安全读取调度与配额配置版本，请检查 config.yaml 原文后重试')
  }
  revision.value = res.yaml_revision
  drift.value = Array.isArray(res.drift) ? res.drift : []
  resetInfo.value = res.reset_info ?? null
  defaultRotator.value = res.defaults?.rotator ?? null
  defaultQuotas.value = res.defaults?.tier_quotas ?? null

  const r = res.rotator || makeDefaultRotator()
  const weights: Record<string, number> = { ...makeDefaultRotator().tier_weights }
  if (r.tier_weights && typeof r.tier_weights === 'object') {
    for (const [k, v] of Object.entries(r.tier_weights)) {
      const canonical = WEIGHT_TIERS.find(t => t.toLowerCase() === k.toLowerCase()) || k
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
  thresholdPercent.value = Math.round(Number(r.stickiness_threshold ?? 0.8) * 1000) / 10

  const nextTiers: Record<string, EditableTier> = {}
  const nextExtras: Record<string, unknown> = {}
  const nextOverrides: EditableOverride[] = []
  const rawTQ = res.tier_quotas && typeof res.tier_quotas === 'object' ? res.tier_quotas : {}
  const knownTierSet = new Set<string>(TIERS)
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
      continue
    }
    const isKnown = knownTierSet.has(k) || TIERS.some(t => t.toLowerCase() === k.toLowerCase())
    if (!isKnown) nextExtras[k] = v
  }
  tiersDraft.value = nextTiers
  extraQuotaKeys.value = nextExtras
  overridesDraft.value = nextOverrides
  baselineSnapshot.value = safeSnapshot()
  loaded.value = true
  problem.value = ''
}

const currentTierDraft = computed(() => tiersDraft.value[activeTier.value])
const editable = computed(() => !!revision.value && !busy.value)
const dirty = computed(() => loaded.value && safeSnapshot() !== baselineSnapshot.value)
const canSave = computed(() => editable.value && dirty.value)

const resetDisplay = computed(() => {
  const info = resetInfo.value
  if (!info?.next_reset_at) return ''
  try {
    const dt = new Date(info.next_reset_at)
    const localText = dt.toLocaleString('zh-CN', { hour12: false, month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
    const secs = Math.max(0, Math.round(info.seconds_until_reset || 0))
    const hrs = Math.floor(secs / 3600)
    const mins = Math.floor((secs % 3600) / 60)
    return `${localText}（约 ${hrs} 小时 ${mins} 分钟后）`
  } catch {
    return info.next_reset_at
  }
})

async function loadConfig() {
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
    matchText: '',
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

function validateBeforeSave(): { rotator: RotatorSettings; tier_quotas: TierQuotaConfig } | null {
  const rotator = serializeRotator()
  if (!Number.isInteger(rotator.max_retries) || rotator.max_retries < 1 || rotator.max_retries > 20) {
    toast.error('最大重试次数必须是 1–20 的整数')
    return null
  }
  if (!Number.isFinite(rotator.stickiness_bonus) || rotator.stickiness_bonus < 0) {
    toast.error('粘性加分必须为非负数值')
    return null
  }
  if (!Number.isFinite(rotator.stickiness_threshold) || rotator.stickiness_threshold < 0 || rotator.stickiness_threshold > 1) {
    toast.error('切号阈值必须在 0%–100% 之间')
    return null
  }
  if (!Number.isFinite(rotator.drip_penalty) || rotator.drip_penalty < 0) {
    toast.error('滴流惩罚分必须为非负数值')
    return null
  }
  for (const [k, v] of Object.entries(rotator.cooldowns)) {
    if (!Number.isInteger(v) || v < 1 || v > 86400) {
      toast.error(`冷却时长 ${k} 必须是 1–86400 秒的整数`)
      return null
    }
  }
  for (const tier of Object.keys(tiersDraft.value)) {
    const tDraft = tiersDraft.value[tier]
    if (!tDraft) continue
    if (!Number.isInteger(Math.round(Number(tDraft.defaultLimit))) || Number(tDraft.defaultLimit) < 1) {
      toast.error(`${tier} 档位 default_limit 必须是正整数`)
      return null
    }
    const seenKeys = new Set<string>()
    for (const rule of tDraft.rules) {
      const rKey = rule.key.trim()
      if (!rKey) {
        toast.error(`${tier} 档位存在空规则名`)
        return null
      }
      if (seenKeys.has(rKey)) {
        toast.error(`${tier} 档位存在重复规则名：${rKey}`)
        return null
      }
      seenKeys.add(rKey)
      const tokens = rule.matchMode === 'glob'
        ? [rule.matchText.trim()].filter(Boolean)
        : rule.matchText.split(/[,，\n]/).map(s => s.trim()).filter(Boolean)
      if (tokens.length === 0) {
        toast.error(`${tier} 规则「${rKey}」至少需要一个匹配关键字`)
        return null
      }
      if (!Number.isFinite(Number(rule.dailyLimit)) || Number(rule.dailyLimit) < 1) {
        toast.error(`${tier} 规则「${rKey}」每日请求上限必须为正整数`)
        return null
      }
      if (rule.dailyTokenLimit !== '' && (!Number.isFinite(Number(rule.dailyTokenLimit)) || Number(rule.dailyTokenLimit) < 0)) {
        toast.error(`${tier} 规则「${rKey}」每日 Token 上限必须为非负整数`)
        return null
      }
    }
  }
  for (const ov of overridesDraft.value) {
    if (!ov.model.trim()) {
      toast.error('模型覆盖列表中存在空模型名')
      return null
    }
    if (ov.isComplex) {
      try {
        JSON.parse(ov.rawJson)
      } catch {
        toast.error(`模型覆盖「${ov.model}」的 JSON 格式无效`)
        return null
      }
    } else if (!Number.isFinite(Number(ov.scalarLimit)) || Number(ov.scalarLimit) < 1) {
      toast.error(`模型覆盖「${ov.model}」的每日上限必须为正整数`)
      return null
    }
  }
  return { rotator, tier_quotas: serializeQuotas() }
}

async function handleSave() {
  if (!active || !canSave.value || !revision.value) return
  const payload = validateBeforeSave()
  if (!payload) return
  busy.value = true
  try {
    const res = await systemApi.updateRotatorConfig({
      base_revision: revision.value,
      rotator: payload.rotator,
      tier_quotas: payload.tier_quotas,
    })
    if (active) {
      accept(res)
      emit('saved')
      toast.success('调度策略与参考配额表已保存并即时生效')
    }
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '未能确认保存结果，请重新读取最新配置')
    }
  } finally {
    busy.value = false
  }
}

async function handleSyncDefaults() {
  if (!active || !revision.value || busy.value) return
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
              v-for="tier in WEIGHT_TIERS"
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
                  </select>
                </td>
                <td class="px-2.5 py-2">
                  <input
                    v-model="rule.matchText"
                    type="text"
                    :disabled="!editable"
                    placeholder="如 helium 或 gemini-3-flash, gemini-3.1-flash-lite"
                    class="w-full min-w-44 rounded border border-slate-200 px-2 py-1 font-mono text-[11px]"
                  >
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
