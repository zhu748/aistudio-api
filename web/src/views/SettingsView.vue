<script setup lang="ts">
import { onMounted, ref, shallowRef, watch } from 'vue'
import { useSettingsReturn, type SettingsTab } from '@/composables/settingsReturn.ts'
import { useApiKeyWrites } from '@/stores/apiKeyWrites.ts'
import { useTransportWrites } from '@/stores/transportWrites.ts'
import { useThinkingWrites } from '@/stores/thinkingWrites.ts'
import { useYamlWrites } from '@/stores/yamlWrites.ts'
import { useLoggingWrites } from '@/stores/loggingWrites.ts'
import { useSettingsRead } from '@/composables/useSettingsRead.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { ConfigYamlSource, SystemConfig } from '@/types/system.ts'
import ApiKeyManagerCard from '@/components/settings/ApiKeyManagerCard.vue'
import LogConfigCard from '@/components/settings/LogConfigCard.vue'
import VisualConfigEditor from '@/components/config/VisualConfigEditor.vue'
import KeepaliveCard from '@/components/settings/KeepaliveCard.vue'
import CookieKeepaliveCard from '@/components/settings/CookieKeepaliveCard.vue'
import OnlineUpdate from '@/components/settings/OnlineUpdate.vue'
import ReconnectCard from '@/components/settings/ReconnectCard.vue'
import AntiTruncationCard from '@/components/settings/AntiTruncationCard.vue'
import MeowWrapCard from '@/components/settings/MeowWrapCard.vue'
import EnhancementsCard from '@/components/settings/EnhancementsCard.vue'
import RotationQuotaCard from '@/components/settings/RotationQuotaCard.vue'
import ThinkingLevelsCard from '@/components/settings/ThinkingLevelsCard.vue'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import {
  AlertCircle,
  Activity,
  Key,
  SlidersHorizontal,
  BrainCircuit,
  CloudDownload,
  Waypoints,
  Gauge,
  ChevronRight,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import SettingsOverview from '@/components/settings/SettingsOverview.vue'

const toast = useToastStore()

const config = ref<SystemConfig | null>(null)
const loading = ref(true)
const staleConfig = ref(false)

const activeTab = useSettingsReturn(() => loading.value ? undefined : !!config.value)
// 懒挂载 + 保活：切回已访问过的 Tab 不再销毁重建组件（原先每个 Tab 用
// v-if，切走即卸载，未保存的表单草稿丢失且每次回来都重新拉取配置）。
// 只记录访问过的 Tab，首次访问前不挂载，避免首屏并发拉四份配置。
const mountedTabs = ref(new Set<SettingsTab>([activeTab.value]))

const tabs: { key: SettingsTab; label: string; desc: string; icon: typeof Activity }[] = [
  { key: 'general', label: '日志与调试', desc: '日志级别与报文转储', icon: Activity },
  { key: 'transport', label: '传输与保活', desc: '断线续接与传输策略', icon: Waypoints },
  { key: 'thinking', label: '思考强度', desc: '模型思考档位与锁定', icon: BrainCircuit },
  { key: 'rotator', label: '调度与配额', desc: '粘性策略与参考配额表', icon: Gauge },
  { key: 'apikeys', label: '客户端密钥', desc: '入站 API 访问控制', icon: Key },
  { key: 'updates', label: '版本与更新', desc: '本机构建与部署状态', icon: CloudDownload },
  { key: 'models', label: '模型与协议规则', desc: '协议映射与 YAML', icon: SlidersHorizontal },
]

const focusedTab = ref<SettingsTab>(activeTab.value)
const tablist = ref<HTMLElement | null>(null)
const content = ref<HTMLElement | null>(null)

function switchTab(tab: SettingsTab) {
  const panel = content.value
  if (tab !== activeTab.value && panel) {
    // The sticky header can cover a positive top. Its actual edge
    // decides visibility; the root's extra spacing is only for landing.
    const doc = panel.ownerDocument
    const view = doc.defaultView
    const top = panel.getBoundingClientRect().top
    const edge = doc.querySelector('header.sticky')?.getBoundingClientRect().bottom ?? 0
    if (top < edge && view) {
      const inset = parseFloat(view.getComputedStyle(doc.documentElement).scrollPaddingTop) || 0
      view.scrollBy({ top: Math.floor(top - Math.max(edge, inset)) })
    }
  }
  activeTab.value = tab
  focusedTab.value = tab
  mountedTabs.value.add(tab)
}

function handleTabKeys(event: KeyboardEvent, index: number) {
  let next: number
  switch (event.key) {
    case 'ArrowLeft':
    case 'ArrowUp':
      next = (index + tabs.length - 1) % tabs.length
      break
    case 'ArrowRight':
    case 'ArrowDown':
      next = (index + 1) % tabs.length
      break
    case 'Home':
      next = 0
      break
    case 'End':
      next = tabs.length - 1
      break
    default:
      return
  }
  event.preventDefault()
  const tab = tabs[next]
  if (!tab) return
  focusedTab.value = tab.key
  tablist.value?.querySelector<HTMLElement>(`#settings-tab-${tab.key}`)?.focus()
}

function restoreTabStop(event: FocusEvent) {
  if (!tablist.value?.contains(event.relatedTarget as Node | null)) {
    focusedTab.value = activeTab.value
  }
}

const reads = useReadOwner()
const session = getTokenGeneration()

// Recovery reads belong only to the editor. A delayed page refresh must
// still update sibling cards, but cannot roll back a newer YAML snapshot.
const yaml = shallowRef<ConfigYamlSource>()
let requested = 0, receivedYaml = 0

// Older servers may omit log settings. A malformed value must not look
// like a default or acknowledge an edit in either of the mounted forms.
function validRuntimeConfig(cfg: SystemConfig) {
  const keep = cfg.upstream_snapshot_keep
  // Keep the existing zero-port default for embedded servers.
  return Number.isInteger(cfg.port) && cfg.port >= 0 && cfg.port <= 65535 &&
    typeof cfg.auth_enabled === 'boolean' && typeof cfg.proxy_configured === 'boolean' &&
    [cfg.web_password_set, cfg.dump_requests, cfg.dump_to_file, cfg.debug_env_active]
      .every(flag => flag === undefined || typeof flag === 'boolean') &&
    (cfg.log_level === undefined || (typeof cfg.log_level === 'string' && cfg.log_level.trim() !== '')) &&
    (cfg.dump_dir === undefined || typeof cfg.dump_dir === 'string') &&
    (keep === undefined || (Number.isInteger(keep) && keep >= 0 && keep <= 1000)) &&
    (cfg.rotator_drift_count === undefined || (Number.isInteger(cfg.rotator_drift_count) && cfg.rotator_drift_count >= 0))
}

async function readConfig(signal: AbortSignal, editorOnly = false) {
  const order = ++requested
  const latest = await systemApi.getConfig(signal)
  if (signal.aborted || session !== getTokenGeneration()) return
  const revision = latest?.yaml_revision
  if (typeof latest?.yaml_content !== 'string' ||
    (revision != null && revision !== '' && (typeof revision !== 'string' || !/^[a-f0-9]{64}$/.test(revision)))) {
    throw new Error('配置原文或版本不完整，请重新读取')
  }
  if (!validRuntimeConfig(latest)) throw new Error('系统配置响应不完整，请重新读取')
  if (!editorOnly) {
    config.value = latest
    staleConfig.value = false
  }
  if (order > receivedYaml) {
    receivedYaml = order
    yaml.value = latest
  }
  return yaml.value
}
const readYaml = (signal: AbortSignal) => readConfig(signal, true)
// A stable getter lets the recovery watcher see each visit without
// rendering the full profile list or rereading a long textarea on tab changes.
const modelsVisible = () => activeTab.value === 'models'

async function loadConfig(sameVisit: () => boolean) {
  if (session !== getTokenGeneration()) return refreshSuperseded
  const signal = reads.begin()
  if (!signal) return refreshSuperseded
  const current = () => reads.owns(signal) && session === getTokenGeneration()
  loading.value = true
  try {
    await readConfig(signal)
    return current() ? true : refreshSuperseded
  } catch (err: unknown) {
    if (!current()) return refreshSuperseded
    staleConfig.value = !!config.value
    if (sameVisit()) toast.error(errorMessage(err, '获取系统配置失败'))
    return false
  } finally {
    if (current()) loading.value = false
    reads.finish(signal)
  }
}

const { refresh, reconcile } = useSettingsRead(activeTab, loadConfig)
onMounted(() => { void refresh() })
usePageRefresh(refresh)
const keyWrites = useApiKeyWrites()
const loggingWrites = useLoggingWrites()
const yamlWrites = useYamlWrites()
const thinkingWrites = useThinkingWrites()
const transport = useTransportWrites()
watch([
  () => transport.reconnect.revision, () => transport.keepalive.revision,
  () => keyWrites.revision, () => loggingWrites.revision, () => yamlWrites.revision, () => thinkingWrites.revision,
], reconcile)
</script>

<template>
  <div class="min-w-0 space-y-5">
    <SettingsOverview :config="config" />
    <p
      v-if="staleConfig"
      role="alert"
      class="text-sm text-amber-800"
    >
      系统配置读取失败，概览仍显示上次读取的结果。请用顶部刷新按钮重试。
    </p>

    <div class="settings-workspace">
      <div class="settings-nav surface-card self-start rounded-2xl p-2.5">
        <h2
          id="settings-nav-title"
          class="px-2 pt-1 pb-2 text-xs font-semibold text-slate-600"
        >
          配置分类
        </h2>
        <div
          ref="tablist"
          class="settings-tabs"
          role="tablist"
          aria-labelledby="settings-nav-title"
          @focusout="restoreTabStop"
        >
          <button
            v-for="(tab, index) in tabs"
            :id="`settings-tab-${tab.key}`"
            :key="tab.key"
            type="button"
            role="tab"
            class="settings-tab"
            :aria-label="tab.label"
            :aria-selected="activeTab === tab.key"
            :aria-controls="`settings-panel-${tab.key}`"
            :tabindex="focusedTab === tab.key ? 0 : -1"
            @focus="focusedTab = tab.key"
            @click="switchTab(tab.key)"
            @keydown="handleTabKeys($event, index)"
          >
            <component
              :is="tab.icon"
              class="size-4 shrink-0 settings-tab-icon"
              aria-hidden="true"
            />
            <span class="min-w-0">
              <span class="flex items-center gap-1.5 text-xs font-semibold leading-tight">
                <span>{{ tab.label }}</span>
                <span
                  v-if="tab.key === 'rotator' && (config?.rotator_drift_count || 0) > 0"
                  class="rounded-full bg-amber-100 px-1.5 py-0.5 text-[10px] font-mono font-semibold text-amber-800"
                  :title="`检测到 ${config?.rotator_drift_count} 处与推荐默认配置的差异`"
                >
                  {{ config?.rotator_drift_count }}
                </span>
              </span>
              <span class="settings-tab-description">{{ tab.desc }}</span>
            </span>
            <ChevronRight
              class="settings-tab-chevron ml-auto size-3.5 shrink-0"
              aria-hidden="true"
            />
          </button>
        </div>
      </div>

      <div
        ref="content"
        class="min-w-0"
      >
        <div
          v-for="tab in tabs"
          v-show="activeTab === tab.key"
          :id="`settings-panel-${tab.key}`"
          :key="tab.key"
          :aria-labelledby="`settings-tab-${tab.key}`"
          role="tabpanel"
          tabindex="0"
          class="min-w-0 space-y-4 rounded-2xl"
        >
          <template v-if="mountedTabs.has(tab.key)">
            <template v-if="tab.key === 'general'">
              <div
                v-if="config && !config.auth_enabled"
                class="flex items-start gap-2.5 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm leading-relaxed text-amber-900"
              >
                <AlertCircle
                  class="mt-0.5 size-4 shrink-0 text-amber-700"
                  aria-hidden="true"
                />
                <p>
                  控制台当前处于免密访问模式。公网部署建议设置环境变量
                  <code class="break-all rounded bg-white/80 px-1 py-0.5 font-mono text-xs font-semibold">AISTUDIO_WEB_PASSWORD</code>
                  开启后台密码保护。
                </p>
              </div>
              <LogConfigCard
                :initial-config="config"
                :config-loading="loading"
                :visible="activeTab === 'general'"
                :yaml-writes="yamlWrites.revision"
              />
            </template>

            <template v-else-if="tab.key === 'transport'">
              <CookieKeepaliveCard
                :visible="activeTab === 'transport'"
                @saved="reconcile"
              />
              <KeepaliveCard
                :visible="activeTab === 'transport'"
                :yaml-revision="config?.yaml_revision"
                @saved="reconcile"
              />
              <ReconnectCard
                :yaml-writes="yamlWrites.revision"
                :visible="activeTab === 'transport'"
                @saved="reconcile"
              />
              <AntiTruncationCard />
              <MeowWrapCard />
              <EnhancementsCard @saved="reconcile" />
            </template>

            <ThinkingLevelsCard
              v-else-if="tab.key === 'thinking'"
              :visible="activeTab === 'thinking'"
              :yaml-writes="yamlWrites.revision"
              @saved="reconcile"
            />
            <RotationQuotaCard
              v-else-if="tab.key === 'rotator'"
              :visible="activeTab === 'rotator'"
              :yaml-writes="yamlWrites.revision"
              @saved="reconcile"
            />
            <ApiKeyManagerCard
              v-else-if="tab.key === 'apikeys'"
              :visible="activeTab === 'apikeys'"
              :web-password-set="config?.web_password_set"
            />
            <OnlineUpdate v-else-if="tab.key === 'updates' && activeTab === 'updates'" />
            <VisualConfigEditor
              v-else-if="tab.key === 'models' && yaml"
              :initial-config="yaml"
              :read-yaml="readYaml"
              :is-visible="modelsVisible"
            />

            <div
              v-if="!config && (tab.key === 'general' || tab.key === 'models')"
              class="surface-card rounded-2xl px-5 py-8 text-center text-sm text-slate-600"
              :role="loading ? 'status' : 'alert'"
            >
              {{ loading ? '正在读取系统配置…' : '暂时无法读取配置，请用顶部刷新按钮重试。' }}
            </div>
          </template>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.settings-workspace {
  display: grid;
  gap: 1.125rem;
}
.settings-tabs {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0.25rem;
}
.settings-tab {
  display: flex;
  align-items: center;
  gap: 0.625rem;
  min-width: 0;
  min-height: 2.75rem;
  padding: 0.5rem 0.625rem;
  border-radius: 0.625rem;
  text-align: left;
  color: var(--color-slate-700);
  cursor: pointer;
}
.settings-tab:hover {
  background: var(--color-slate-50);
}
.settings-tab[aria-selected='true'] {
  background: var(--color-brand-50);
  color: var(--color-brand-700);
}
.settings-tab-icon {
  color: var(--color-slate-500);
}
.settings-tab[aria-selected='true'] .settings-tab-icon {
  color: var(--color-brand-600);
}
.settings-tab-description,
.settings-tab-chevron {
  display: none;
}
@media (min-width: 40rem) {
  .settings-tabs {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
}
@media (min-width: 80rem) {
  .settings-workspace {
    grid-template-columns: 13.25rem minmax(0, 1fr);
  }
  .settings-tabs {
    grid-template-columns: minmax(0, 1fr);
  }
  .settings-tab {
    min-height: 3.25rem;
  }
  .settings-tab-description {
    display: block;
    margin-top: 0.25rem;
    font-size: 0.6875rem;
    color: var(--color-slate-600);
  }
  .settings-tab[aria-selected='true'] .settings-tab-chevron {
    display: block;
  }
}
/* Only pin when one focused tab fits below the header. Keep the rest
   reachable without scrolling the form, including the 4px focus outline. */
@media (min-width: 80rem) and (min-height: 10rem) {
  .settings-nav {
    position: sticky;
    top: var(--topbar-clearance);
    max-height: calc(100dvh - var(--topbar-clearance));
    overflow-y: auto;
    scroll-padding-block: 4px;
  }
}
</style>
