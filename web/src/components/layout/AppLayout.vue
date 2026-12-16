<script setup lang="ts">
import { ref, nextTick, provide, watch, onMounted, onBeforeUnmount, useId } from 'vue'
import { provideDirectoryReading } from '@/components/accounts/directoryReading.ts'
import { createQuotaReturn, quotaReturnKey } from '@/components/accounts/quotaReturn.ts'
import { createDetailReturn, detailReturnKey } from '@/components/accounts/detailReturn.ts'
import { directoryFiltersKey, createDirectoryFilters } from '@/components/accounts/directoryFilters.ts'
import { dashboardReturnKey, type DashboardOpener } from '@/composables/dashboardReturn.ts'
import { createStatsReturn, statsReturnKey } from '@/composables/statsReturn.ts'
import { createHistoryReturns, historyEntry, trackHistoryBranches } from '@/composables/historyEntry.ts'
import { createLogReturn, provideLogReturn } from '@/components/logs/logReturn.ts'
import { createRequestReturn, requestReturnKey } from '@/composables/requestReturn.ts'
import { createSettingsReturn, provideSettingsReturn } from '@/composables/settingsReturn.ts'
import { proxyOverviewKey, type ProxyPosition } from '@/composables/proxyOverview.ts'
import { provideRequestHistorySnapshot } from '@/composables/requestHistorySnapshot.ts'
import { useSystemStore } from '@/stores/system.ts'
import { useRefreshFeedback } from '@/composables/usePageRefresh.ts'
import { isTopModal, pushModal, removeModal, topModal } from '@/composables/modalScroll.ts'
import { useRoute, useRouter } from 'vue-router'
import { useAuthStore } from '@/stores/auth.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { getTokenGeneration } from '@/api/client.ts'
import Sidebar from './Sidebar.vue'
import Topbar from './Topbar.vue'
import TokenSettingsModal from '@/components/modals/TokenSettingsModal.vue'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const { confirm } = useConfirm()
const accountsStore = useAccountsStore()
accountsStore.syncReadSession()
const toast = useToastStore()
const systemStore = useSystemStore()
const filters = createDirectoryFilters()
provide(directoryFiltersKey, filters)
const directoryReading = provideDirectoryReading(filters)
const quota = createQuotaReturn()
provide(quotaReturnKey, quota)
const accountDetail = createDetailReturn()
provide(detailReturnKey, accountDetail)
const dashboardReturn = createHistoryReturns<DashboardOpener>(origin => origin.length)
provide(dashboardReturnKey, dashboardReturn)
const stats = createStatsReturn()
provide(statsReturnKey, stats)
const proxyScroll = createHistoryReturns<ProxyPosition>(() => 0)
provide(proxyOverviewKey, { scroll: proxyScroll })
const logReturn = createLogReturn()
const requestReturn = createRequestReturn()
const settingsReturn = createSettingsReturn()
trackHistoryBranches(router, logReturn, requestReturn, settingsReturn, proxyScroll, dashboardReturn, stats, accountDetail, quota, directoryReading)
const logViewKey = provideLogReturn(logReturn)
provide(requestReturnKey, requestReturn)
const { key: settingsViewKey, active: settingsTab } = provideSettingsReturn(settingsReturn)
provideRequestHistorySnapshot(() => auth.token, () => auth.canAccess, () => systemStore.historyGeneration)

const desktopQuery = window.matchMedia('(min-width: 64rem)')
const mobile = ref(!desktopQuery.matches)
const sidebar = ref<InstanceType<typeof Sidebar> | null>(null)
const topbar = ref<InstanceType<typeof Topbar> | null>(null)
const main = ref<HTMLElement | null>(null)
const drawerId = useId()
const sidebarOpen = ref(false)
const tokenModalOpen = ref(false)

const { refreshing, refresh: handleRefresh } = useRefreshFeedback([() => route.name, settingsViewKey, settingsTab], (ok) => {
  if (ok) toast.success('当前页面数据已刷新')
  else toast.error('部分数据刷新失败，请查看页面提示')
})

async function openSidebar() {
  if (!mobile.value || topModal()) return
  pushModal({
    id: drawerId, host: () => sidebar.value?.noticeHost,
    panel: () => sidebar.value?.panel, close: closeSidebar,
  })
  sidebarOpen.value = true
  await nextTick()
  if (isTopModal(drawerId)) sidebar.value?.focusDrawer()
}

function restoreNavigationFocus() {
  if (topModal()) return
  const active = document.activeElement
  if (!mobile.value) {
    // Keep a link that is still visible in the desktop sidebar.
    if (active === document.body) main.value?.focus({ preventScroll: true })
  } else if (active === document.body || sidebar.value?.panel?.contains(active) || active?.closest('[role="dialog"]')) {
    // A leaving confirmation can still hold focus until its transition ends.
    topbar.value?.focusMenu()
  }
}

// For an already-loaded route, let the visit watcher close the drawer
// in the destination render. Restoring focus first forces the browser to
// restyle a whole outgoing list just to remove inert before discarding it.
// Keep just route names, not the visited URLs or the pages themselves.
const visited = new Set([route.name])
let drawerFallback: ReturnType<typeof setTimeout> | undefined
function onNavigate(name: typeof route.name) {
  if (!sidebarOpen.value) return
  // The sidebar emits in capture, before RouterLink starts a settings
  // leave confirmation. Its opener must be the menu, not an inert link.
  if (route.name === 'settings' || name === route.name || !visited.has(name)) return void closeSidebar()
  // A guard, cancelled navigation or modified click may not commit.
  drawerFallback ??= setTimeout(() => void closeSidebar(), 0)
}

async function closeSidebar() {
  if (!sidebarOpen.value) return
  clearTimeout(drawerFallback)
  drawerFallback = undefined
  const wasTop = isTopModal(drawerId)
  removeModal(drawerId)
  sidebarOpen.value = false
  await nextTick()
  // A confirmation or a destination control may already own focus.
  if (wasTop) restoreNavigationFocus()
}

async function openTokenModal() {
  await closeSidebar()
  tokenModalOpen.value = true
}

async function handleLogout() {
  const owner = getTokenGeneration()
  const fromNavigation = sidebarOpen.value || sidebar.value?.panel?.contains(document.activeElement)
  const accepted = await confirm({
    title: '退出当前会话',
    message: '将退出当前登录并清除本浏览器保存的会话凭据，确定继续吗？',
    confirmText: '退出登录',
    variant: 'danger',
  })
  if (getTokenGeneration() !== owner) return
  if (!accepted) {
    // Back can close the drawer underneath this confirmation.
    if (fromNavigation && mobile.value) restoreNavigationFocus()
    return
  }

  const ended = auth.endSession()
  const signedOut = getTokenGeneration()
  tokenModalOpen.value = false
  void router.push('/login')
  const revoked = await ended
  if (signedOut !== getTokenGeneration()) return
  if (revoked) toast.info('已退出登录')
  else toast.warning('本机已退出，暂时无法确认服务端会话是否已注销。')
}

function handleViewportChange(event: MediaQueryListEvent) {
  mobile.value = !event.matches
  if (event.matches) void closeSidebar()
  else if (sidebar.value?.panel?.contains(document.activeElement)) void nextTick(restoreNavigationFocus)
}

// Back/Forward can reuse the same view, even at an identical URL. A
// replacement (e.g. a corrected page number) isn't a new history entry.
watch([() => route.name, () => historyEntry(route.fullPath)?.position], () => {
  visited.add(route.name)
  void closeSidebar()
})

onMounted(() => {
  desktopQuery.addEventListener('change', handleViewportChange)
  // Child views may already have populated or started loading this snapshot.
  if (!accountsStore.loading && !accountsStore.accounts.length) {
    void accountsStore.fetchAll()
  }
})

onBeforeUnmount(() => {
  clearTimeout(drawerFallback)
  desktopQuery.removeEventListener('change', handleViewportChange)
  removeModal(drawerId)
})
</script>

<template>
  <div class="gateway-shell min-h-dvh">
    <a
      href="#gateway-content"
      :inert="sidebarOpen"
      class="fixed top-2 left-2 z-50 -translate-y-20 rounded-lg bg-brand-700 px-4 py-2 text-sm font-medium text-white focus:translate-y-0"
      @click.prevent="main?.focus()"
    >跳到主要内容</a>

    <Sidebar
      ref="sidebar"
      :mobile="mobile"
      :open="sidebarOpen"
      @close="closeSidebar()"
      @navigate="onNavigate"
      @open-token-modal="openTokenModal"
      @logout="handleLogout"
    />

    <div
      class="min-w-0 lg:pl-(--gateway-sidebar-width) motion-reduce:transition-none"
      :inert="sidebarOpen"
    >
      <Topbar
        ref="topbar"
        :title="route.meta.title || 'AI Studio Gateway'"
        :subtitle="route.meta.subtitle"
        :refreshing="refreshing"
        :navigation-open="sidebarOpen"
        @toggle-sidebar="openSidebar"
        @open-token-modal="openTokenModal"
        @refresh="handleRefresh"
      />

      <main
        id="gateway-content"
        ref="main"
        tabindex="-1"
        class="mx-auto w-full max-w-[1440px] p-4 outline-none sm:px-7 sm:py-6 xl:px-8"
      >
        <slot :key="settingsViewKey ?? logViewKey" />
      </main>
    </div>

    <TokenSettingsModal
      v-model="tokenModalOpen"
      @logout="handleLogout"
    />
  </div>
</template>

<style scoped>
.gateway-shell { --gateway-sidebar-width: 15.75rem; }
</style>
