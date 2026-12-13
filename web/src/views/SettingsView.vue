<script setup lang="ts">
import { onMounted, onScopeDispose, ref } from 'vue'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { SystemConfig } from '@/types/system.ts'
import ApiKeyManagerCard from '@/components/settings/ApiKeyManagerCard.vue'
import LogConfigCard from '@/components/settings/LogConfigCard.vue'
import VisualConfigEditor from '@/components/config/VisualConfigEditor.vue'
import KeepaliveCard from '@/components/settings/KeepaliveCard.vue'
import OnlineUpdate from '@/components/settings/OnlineUpdate.vue'
import ReconnectCard from '@/components/settings/ReconnectCard.vue'
import AntiTruncationCard from '@/components/settings/AntiTruncationCard.vue'
import ThinkingLevelsCard from '@/components/settings/ThinkingLevelsCard.vue'
import { usePageRefresh } from '@/composables/usePageRefresh.ts'
import {
  Server,
  CheckCircle2,
  AlertCircle,
  Cpu,
  Globe,
  Lock,
  Activity,
  KeyRound,
  Key,
  SlidersHorizontal,
  BrainCircuit,
  CloudDownload,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const toast = useToastStore()

const config = ref<SystemConfig | null>(null)
const loading = ref(false)

type SettingsTab = 'general' | 'transport' | 'thinking' | 'apikeys' | 'models' | 'updates'
const activeTab = ref<SettingsTab>('general')
// 懒挂载 + 保活：切回已访问过的 Tab 不再销毁重建组件（原先每个 Tab 用
// v-if，切走即卸载，未保存的表单草稿丢失且每次回来都重新拉取配置）。
// 只记录访问过的 Tab，首次访问前不挂载，避免首屏并发拉四份配置。
const mountedTabs = ref<Set<SettingsTab>>(new Set<SettingsTab>(['general']))

function switchTab(tab: SettingsTab) {
  activeTab.value = tab
  mountedTabs.value.add(tab)
}

const tabs: { key: SettingsTab; label: string; desc: string; icon: typeof Activity }[] = [
  { key: 'general', label: '日志与调试', desc: '日志级别与请求报文转储', icon: Activity },
  { key: 'transport', label: '传输与保活', desc: '断线保留、抗截断与出站保活', icon: KeyRound },
  { key: 'thinking', label: '思考强度', desc: '按模型设置并锁定思考档位', icon: BrainCircuit },
  { key: 'apikeys', label: '客户端密钥', desc: '入站 API Keys 鉴权管理', icon: Key },
  { key: 'updates', label: '版本与更新', desc: '检查版本与部署状态', icon: CloudDownload },
  { key: 'models', label: '模型与协议规则', desc: 'OpenAI/Claude 映射与 YAML', icon: SlidersHorizontal },
]

let readVersion = 0
onScopeDispose(() => { readVersion++ })

async function loadConfig() {
  const version = ++readVersion
  loading.value = true
  try {
    const latest = await systemApi.getConfig()
    // A refresh begun before Save must not undo the newer post-save reload.
    if (version === readVersion) config.value = latest
    return true
  } catch (err: unknown) {
    if (version === readVersion) toast.error(errorMessage(err, '获取系统配置失败'))
    return false
  } finally {
    if (version === readVersion) loading.value = false
  }
}

onMounted(() => {
  void loadConfig()
})
usePageRefresh(loadConfig)
</script>

<template>
  <div class="space-y-5">
    <!-- Compact Runtime Telemetry Bar -->
    <div class="grid grid-cols-2 lg:grid-cols-4 gap-3.5">
      <div
        class="bg-white border border-slate-200/90 rounded-xl p-3.5 shadow-2xs flex items-center justify-between"
      >
        <div>
          <div class="text-[11px] font-semibold text-slate-400 uppercase tracking-wider">
            监听端口
          </div>
          <div class="text-base font-bold text-slate-900 font-mono tabular-nums mt-0.5">
            :{{ config?.port || 8080 }}
          </div>
        </div>
        <div class="w-8 h-8 rounded-lg bg-slate-100 text-slate-600 flex items-center justify-center">
          <Server class="w-4 h-4" />
        </div>
      </div>

      <div
        class="bg-white border border-slate-200/90 rounded-xl p-3.5 shadow-2xs flex items-center justify-between"
      >
        <div>
          <div class="text-[11px] font-semibold text-slate-400 uppercase tracking-wider">
            日志级别
          </div>
          <div class="flex items-baseline gap-2 mt-0.5">
            <span class="text-base font-bold text-slate-900 font-mono">{{
              config?.log_level || 'INFO'
            }}</span>
            <span class="text-[11px] text-slate-400">{{
              config?.dump_to_file ? '· 正文转储开' : '· 正文转储关'
            }}</span>
          </div>
        </div>
        <div class="w-8 h-8 rounded-lg bg-brand-50 text-brand-600 flex items-center justify-center">
          <Cpu class="w-4 h-4" />
        </div>
      </div>

      <div
        class="bg-white border border-slate-200/90 rounded-xl p-3.5 shadow-2xs flex items-center justify-between"
      >
        <div>
          <div class="text-[11px] font-semibold text-slate-400 uppercase tracking-wider">
            全局出口代理
          </div>
          <div class="text-sm font-bold mt-0.5">
            <span
              v-if="config?.proxy_configured"
              class="text-emerald-600 flex items-center gap-1"
            >
              <CheckCircle2 class="w-3.5 h-3.5" /> 已启用代理
            </span>
            <span
              v-else
              class="text-slate-600"
            >直连模式</span>
          </div>
        </div>
        <div class="w-8 h-8 rounded-lg bg-sky-50 text-sky-600 flex items-center justify-center">
          <Globe class="w-4 h-4" />
        </div>
      </div>

      <div
        class="bg-white border border-slate-200/90 rounded-xl p-3.5 shadow-2xs flex items-center justify-between"
      >
        <div>
          <div class="text-[11px] font-semibold text-slate-400 uppercase tracking-wider">
            控制台鉴权
          </div>
          <div class="text-sm font-bold mt-0.5">
            <span
              v-if="config?.auth_enabled"
              class="text-emerald-600 flex items-center gap-1"
            >
              <CheckCircle2 class="w-3.5 h-3.5" /> 密码已保护
            </span>
            <span
              v-else
              class="text-amber-600 flex items-center gap-1"
            >
              <AlertCircle class="w-3.5 h-3.5" /> 免密访问
            </span>
          </div>
        </div>
        <div class="w-8 h-8 rounded-lg bg-slate-100 text-slate-600 flex items-center justify-center">
          <Lock class="w-4 h-4" />
        </div>
      </div>
    </div>

    <!-- Section Sub-Navigation Tabs -->
    <div
      class="bg-white border border-slate-200/90 rounded-xl p-1.5 shadow-2xs grid grid-cols-2 md:flex md:items-center gap-1.5"
    >
      <button
        v-for="tab in tabs"
        :key="tab.key"
        type="button"
        class="min-w-0 md:flex-1 flex items-center justify-start gap-2.5 px-3 py-2.5 rounded-lg text-left transition-all cursor-pointer"
        :class="
          activeTab === tab.key
            ? 'bg-slate-900 text-white shadow-2xs'
            : 'text-slate-600 hover:bg-slate-50 hover:text-slate-900'
        "
        @click="switchTab(tab.key)"
      >
        <component
          :is="tab.icon"
          class="w-4 h-4 shrink-0"
          :class="activeTab === tab.key ? 'text-brand-400' : 'text-slate-400'"
        />
        <div class="min-w-0">
          <div class="text-xs font-semibold leading-tight truncate">
            {{ tab.label }}
          </div>
          <div
            class="hidden md:block text-[10px] truncate mt-0.5"
            :class="activeTab === tab.key ? 'text-slate-300' : 'text-slate-400'"
          >
            {{ tab.desc }}
          </div>
        </div>
      </button>
    </div>

    <!-- Tab 1: General & Logging -->
    <div
      v-if="mountedTabs.has('general')"
      v-show="activeTab === 'general'"
      class="space-y-4"
    >
      <div
        v-if="config && !config.auth_enabled"
        class="px-4 py-3 bg-amber-50/80 border border-amber-200/80 rounded-xl flex items-center justify-between gap-3 text-xs text-amber-900"
      >
        <div class="flex items-center gap-2">
          <AlertCircle class="w-4 h-4 text-amber-600 shrink-0" />
          <span>控制台当前处于免密访问模式。公网部署建议设置环境变量
            <code class="font-mono font-semibold bg-white/80 px-1.5 py-0.5 rounded border border-amber-200">AISTUDIO_WEB_PASSWORD</code>
            开启后台密码保护。</span>
        </div>
      </div>

      <LogConfigCard
        v-if="config"
        :initial-config="config"
        @saved="loadConfig"
      />
    </div>

    <!-- Tab 2: Anti-Truncation Transport & Keepalive -->
    <div
      v-if="mountedTabs.has('transport')"
      v-show="activeTab === 'transport'"
      class="space-y-5"
    >
      <KeepaliveCard />
      <ReconnectCard :visible="activeTab === 'transport'" />
      <AntiTruncationCard />
    </div>

    <!-- Tab 3: Thinking Levels -->
    <div
      v-if="mountedTabs.has('thinking')"
      v-show="activeTab === 'thinking'"
    >
      <ThinkingLevelsCard />
    </div>

    <!-- Tab 4: Client API Keys -->
    <div
      v-if="mountedTabs.has('apikeys')"
      v-show="activeTab === 'apikeys'"
    >
      <ApiKeyManagerCard />
    </div>

    <OnlineUpdate v-if="activeTab === 'updates'" />

    <!-- Tab 5: Model Rules, Protocol Compat & YAML -->
    <div
      v-if="mountedTabs.has('models')"
      v-show="activeTab === 'models'"
    >
      <VisualConfigEditor
        v-if="config"
        :initial-config="config"
        @saved="loadConfig"
      />
    </div>
  </div>
</template>
