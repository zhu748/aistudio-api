<script setup lang="ts">
import { computed, ref } from 'vue'
import { Key, LogOut, Copy, Check, X } from 'lucide-vue-next'
import { useAuthStore } from '@/stores/auth.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useRouter } from 'vue-router'
import { useSystemHealth, type SystemHealthState } from '@/composables/useSystemHealth.ts'
import { useClipboard } from '@/composables/useClipboard.ts'
import type { RouteGroup } from '@/router/index.ts'
import GatewayMark from './GatewayMark.vue'

const props = defineProps<{ mobile: boolean; open: boolean }>()
const emit = defineEmits<{ close: []; navigate: []; openTokenModal: []; logout: [] }>()

const authStore = useAuthStore()
const accountsStore = useAccountsStore()
const router = useRouter()
const { state: healthState, readiness } = useSystemHealth(30000)
const { copied, copy } = useClipboard()
const panel = ref<HTMLElement | null>(null)
const closeButton = ref<HTMLButtonElement | null>(null)

const noticeHost = ref<HTMLElement | null>(null)
defineExpose({ noticeHost, focusDrawer: () => closeButton.value?.focus() })

const protocolEndpoints = [
  { id: 'gemini', label: 'Gemini', path: '/v1beta', copyPath: '/v1beta' },
  { id: 'openai', label: 'OpenAI', path: '/v1/chat/*', copyPath: '/v1' },
  { id: 'claude', label: 'Claude', path: '/v1/messages', copyPath: '' },
]

const healthLabels: Record<SystemHealthState, string> = {
  online: '模型服务就绪',
  degraded: '在线 · 尚未就绪',
  offline: '网关服务离线',
  checking: '健康探测中…',
}

const groups: { id: RouteGroup; label: string }[] = [
  { id: 'overview', label: '概览' },
  { id: 'observability', label: '监控与排查' },
  { id: 'management', label: '管理' },
]

const navigation = router.getRoutes().flatMap(({ meta, name, path }) =>
  meta.navigation ? [{ ...meta.navigation, name, path, title: meta.title }] : [],
)
const navGroups = groups.map(({ id, label }) => ({
  label,
  items: navigation.filter((item) => item.group === id).sort((a, b) => a.order - b.order),
}))

const accountCountBadge = computed(() => {
  if (!accountsStore.listReady) return ''
  const total = accountsStore.poolHealth.all
  return total ? `${accountsStore.sidebarReady}/${total}` : ''
})

function copyEndpoint(item: typeof protocolEndpoints[number]) {
  const fullUrl = `${window.location.origin}${item.copyPath}`
  void copy(fullUrl, item.id, `已复制 ${item.label} Base URL: ${fullUrl}`)
}

function handleDrawerKeydown(event: KeyboardEvent) {
  if (!props.mobile || !props.open) return
  if (event.key === 'Escape') {
    event.stopPropagation()
    emit('close')
  } else if (event.key === 'Tab') {
    const available = Array.from(panel.value?.querySelectorAll<HTMLElement>('a[href], button:not(:disabled)') || [])
    const first = available[0]
    const last = available.at(-1)
    if (event.shiftKey && document.activeElement === first) {
      event.preventDefault()
      last?.focus()
    } else if (!event.shiftKey && document.activeElement === last) {
      event.preventDefault()
      first?.focus()
    }
  }
}
</script>

<template>
  <div
    v-if="mobile && open"
    aria-hidden="true"
    class="fixed inset-0 z-40 bg-slate-950/55 backdrop-blur-xs"
    @click="emit('close')"
  />

  <aside
    id="console-navigation"
    ref="panel"
    :role="mobile && open ? 'dialog' : undefined"
    :aria-modal="mobile && open ? true : undefined"
    aria-label="控制台导航"
    :inert="mobile && !open"
    :aria-hidden="mobile && !open ? true : undefined"
    class="gateway-sidebar fixed inset-y-0 left-0 z-40 flex max-w-[calc(100%-2rem)] flex-col text-slate-300 transition-transform duration-200 motion-reduce:transition-none"
    :class="mobile && !open ? '-translate-x-full' : 'translate-x-0'"
    @keydown="handleDrawerKeydown"
  >
    <div class="gateway-sidebar-brand">
      <GatewayMark class="h-9 w-9" />
      <div class="min-w-0 flex-1">
        <div class="truncate text-[15px] font-semibold tracking-tight text-white">
          AI Studio Gateway
        </div>
        <div class="mt-0.5 font-mono text-[10px] font-medium tracking-[.16em] text-slate-400">
          MANAGEMENT CONSOLE
        </div>
      </div>
      <button
        v-if="mobile"
        ref="closeButton"
        type="button"
        aria-label="关闭导航"
        class="sidebar-icon-button -mr-2"
        @click="emit('close')"
      >
        <X
          :size="18"
          aria-hidden="true"
        />
      </button>
    </div>

    <div class="flex-1 overflow-y-auto overscroll-contain px-3 py-5">
      <nav
        aria-label="主导航"
        class="flex flex-col gap-5"
      >
        <div
          v-for="group in navGroups"
          :key="group.label"
        >
          <div class="sidebar-section-label">
            {{ group.label }}
          </div>
          <div class="grid gap-1">
            <router-link
              v-for="item in group.items"
              :key="item.path"
              :to="item.path"
              class="sidebar-link"
              @click="emit('navigate')"
            >
              <component
                :is="item.icon"
                class="sidebar-link-icon"
                aria-hidden="true"
              />
              <span class="min-w-0 flex-1 truncate">{{ item.title }}</span>
              <span
                v-if="item.name === 'accounts' && accountCountBadge"
                class="sidebar-count"
              >
                {{ accountCountBadge }}
              </span>
            </router-link>
          </div>
        </div>
      </nav>

      <div class="mt-6 border-t border-white/10 pt-4">
        <div class="sidebar-section-label mb-2">
          协议端点
        </div>
        <div class="grid gap-1.5">
          <button
            v-for="ep in protocolEndpoints"
            :key="ep.id"
            type="button"
            class="sidebar-endpoint"
            :aria-label="`复制 ${ep.label} Base URL`"
            :title="`复制 ${ep.label} Base URL`"
            @click="copyEndpoint(ep)"
          >
            <span>{{ ep.label }}</span>
            <span class="ml-auto font-mono text-[11px] text-slate-300">{{ ep.path }}</span>
            <Check
              v-if="copied === ep.id"
              class="h-3 w-3 text-emerald-400"
              aria-hidden="true"
            />
            <Copy
              v-else
              class="h-3 w-3 text-slate-400"
              aria-hidden="true"
            />
          </button>
        </div>
      </div>
    </div>

    <div
      ref="noticeHost"
      class="shrink-0"
    />

    <div class="grid gap-2 border-t border-white/10 p-3">
      <button
        v-if="authStore.authEnabled"
        type="button"
        class="sidebar-link text-left"
        @click="emit('openTokenModal')"
      >
        <Key
          class="sidebar-link-icon"
          aria-hidden="true"
        />
        <span>登录会话</span>
      </button>
      <div class="flex min-h-10 items-center gap-2 rounded-lg border border-white/10 bg-white/5 pl-3 pr-1">
        <div
          role="status"
          class="flex min-w-0 flex-1 items-center gap-2 text-xs text-slate-200"
          :title="readiness ? `可用账号 ${readiness.available_accounts} · 签名服务${readiness.signer_ok ? '就绪' : '不可用'}` : undefined"
        >
          <span
            class="sidebar-status-dot"
            :data-state="healthState"
            aria-hidden="true"
          />
          {{ healthLabels[healthState] }}
        </div>
        <button
          v-if="authStore.authEnabled"
          type="button"
          aria-label="退出登录"
          title="退出登录"
          class="sidebar-icon-button hover:text-rose-300"
          @click="emit('logout')"
        >
          <LogOut
            :size="15"
            aria-hidden="true"
          />
        </button>
      </div>
    </div>
  </aside>
</template>

<style scoped>
.gateway-sidebar {
  width: var(--gateway-sidebar-width);
  background: #101324;
  border-right: 1px solid #272b42;
}
.gateway-sidebar[aria-modal="true"] { box-shadow: 12px 0 36px rgb(11 14 26 / 18%); }
.gateway-sidebar-brand {
  display: flex;
  flex: none;
  min-height: 76px;
  align-items: center;
  gap: 10px;
  padding: 12px 17px;
  border-bottom: 1px solid #272b42;
  background: radial-gradient(ellipse at 0% 0%, #262149 0, transparent 72%);
}
.sidebar-section-label {
  padding: 0 11px 6px;
  color: #a2a9be;
  font-size: 11px;
  font-weight: 600;
  letter-spacing: .075em;
}
.sidebar-link, .sidebar-endpoint {
  display: flex;
  width: 100%;
  align-items: center;
  border: 1px solid transparent;
  border-radius: 9px;
  cursor: pointer;
  transition: background-color 140ms, color 140ms;
}
.sidebar-link {
  min-height: 41px;
  gap: 10px;
  padding: 6px 11px;
  font-size: 13px;
  font-weight: 500;
}
.sidebar-link:hover, .sidebar-icon-button:hover {
  background: #20253b;
  color: #fff;
}
.sidebar-link[aria-current="page"] {
  border-color: #424171;
  background: #302854;
  box-shadow: inset 2px 0 #a99aff;
  color: #f2edff;
  font-weight: 600;
}
.sidebar-link-icon {
  width: 16px;
  height: 16px;
  flex: none;
  color: #a4aec9;
}
.sidebar-link[aria-current="page"] .sidebar-link-icon {
  color: #c4b7ff;
}
.sidebar-count {
  border-radius: 5px;
  padding: 2px 5px;
  background: rgb(255 255 255 / 8%);
  font: 10px var(--font-mono);
}
.sidebar-endpoint {
  min-height: 34px;
  gap: 8px;
  padding: 5px 10px;
  border-color: #2b3048;
  background: #191d30;
  font-size: 12px;
}
.sidebar-endpoint:hover {
  border-color: #54517c;
  background: #29263f;
  color: #fff;
}
.sidebar-icon-button {
  display: grid;
  width: 36px;
  height: 36px;
  flex: none;
  place-items: center;
  border-radius: 8px;
  cursor: pointer;
}
@media (max-width: 63.999rem) {
  .gateway-sidebar { width: 18rem; }
  .sidebar-link { min-height: 44px; }
  .sidebar-icon-button { width: 44px; height: 44px; }
}
.sidebar-link:focus-visible, .sidebar-endpoint:focus-visible, .sidebar-icon-button:focus-visible {
  outline: 2px solid #c4b7ff;
  outline-offset: 1px;
}
.sidebar-status-dot {
  width: 7px;
  height: 7px;
  flex: none;
  border-radius: 50%;
  background: #fbbf24;
}
.sidebar-status-dot[data-state="online"] { background: #34d399; }
.sidebar-status-dot[data-state="offline"] { background: #fb7185; }
</style>
