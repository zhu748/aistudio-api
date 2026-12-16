<script setup lang="ts">
import { computed, ref } from 'vue'
import { Menu, Key, RefreshCw, ShieldAlert, ShieldCheck, Radio } from 'lucide-vue-next'
import { useAuthStore } from '@/stores/auth.ts'
import { useAccountsStore } from '@/stores/accounts.ts'

defineProps<{
  title: string
  subtitle?: string
  refreshing?: boolean
  navigationOpen: boolean
}>()

const emit = defineEmits<{
  toggleSidebar: []
  openTokenModal: []
  refresh: []
}>()

const menuButton = ref<HTMLButtonElement | null>(null)
defineExpose({ focusMenu: () => menuButton.value?.focus({ preventScroll: true }) })

const authStore = useAuthStore()
const accountsStore = useAccountsStore()
const activeNode = computed(() => {
  const acc = accountsStore.activeAccount
  if (!acc) return null
  const label = acc.email || acc.name || acc.id
  const slot = acc.auth_user != null && acc.auth_user !== '' ? `u/${acc.auth_user}` : ''
  return { label, slot, tier: acc.tier || 'Free', stale: accountsStore.activeStatus === 'stale' }
})
</script>

<template>
  <header class="sticky top-0 z-30 border-b border-slate-200 bg-white">
    <div class="mx-auto flex min-h-[76px] max-w-[1440px] items-center justify-between gap-2 px-3 sm:gap-5 sm:px-7 xl:px-8 motion-reduce:transition-none">
      <div class="flex min-w-0 items-center gap-2 sm:gap-3">
        <button
          ref="menuButton"
          type="button"
          aria-label="打开导航"
          aria-controls="console-navigation"
          :aria-expanded="navigationOpen"
          class="toolbar-button inline-flex w-11 shrink-0 px-0 lg:hidden"
          @click="emit('toggleSidebar')"
        >
          <Menu
            :size="19"
            aria-hidden="true"
          />
        </button>
        <div class="min-w-0">
          <h1 class="wrap-break-word text-base font-bold leading-tight tracking-tight text-slate-950 sm:text-xl">
            {{ title }}
          </h1>
          <p
            v-if="subtitle"
            class="mt-1 hidden text-xs leading-snug text-slate-600 sm:block"
          >
            {{ subtitle }}
          </p>
        </div>
      </div>

      <div class="flex shrink-0 items-center gap-1.5 sm:gap-2">
        <router-link
          v-if="activeNode"
          to="/accounts"
          class="toolbar-button hidden max-w-36 font-mono md:inline-flex xl:max-w-52"
          :title="`${activeNode.stale ? '上次激活' : '当前激活'}调度节点: ${activeNode.label} (${activeNode.tier})，点击前往账号池`"
        >
          <Radio
            v-if="!activeNode.stale"
            class="h-3.5 w-3.5 shrink-0 text-emerald-600"
            aria-hidden="true"
          />
          <span
            v-else
            class="shrink-0 text-amber-800"
          >上次</span>
          <span
            v-if="activeNode.slot"
            class="shrink-0 font-semibold text-brand-700"
          >{{ activeNode.slot }}</span>
          <span class="truncate">{{ activeNode.label }}</span>
        </router-link>

        <span
          class="items-center gap-1.5 rounded-full px-2.5 py-1 text-xs font-medium"
          :class="authStore.authEnabled ? 'hidden bg-emerald-50 text-emerald-800 md:inline-flex' : 'inline-flex bg-amber-50 text-amber-900'"
        >
          <ShieldCheck
            v-if="authStore.authEnabled"
            class="h-3.5 w-3.5"
            aria-hidden="true"
          />
          <ShieldAlert
            v-else
            class="h-3.5 w-3.5"
            aria-hidden="true"
          />
          {{ authStore.authEnabled ? '已鉴权' : '免密访问' }}
        </span>

        <button
          type="button"
          :aria-disabled="refreshing"
          :aria-busy="refreshing"
          aria-label="刷新当前页面"
          title="刷新当前页面"
          class="toolbar-button inline-flex w-11 sm:w-auto"
          @click="!refreshing && emit('refresh')"
        >
          <RefreshCw
            class="h-4 w-4 shrink-0"
            :class="{ 'motion-safe:animate-spin text-brand-600': refreshing }"
            aria-hidden="true"
          />
          <span class="hidden sm:inline">刷新</span>
        </button>

        <button
          v-if="authStore.authEnabled"
          type="button"
          class="toolbar-button toolbar-session inline-flex w-11 sm:w-auto"
          aria-label="登录会话管理"
          title="登录会话管理"
          @click="emit('openTokenModal')"
        >
          <Key
            class="h-4 w-4 shrink-0"
            aria-hidden="true"
          />
          <span class="hidden sm:inline">会话</span>
        </button>
      </div>
    </div>
  </header>
</template>

<style scoped>
.toolbar-button {
  /* The sticky controls already occupy the reserved strip. Cancel the
     root inset for their focus scroll, not for targets in the page. */
  scroll-margin-top: calc(-1 * var(--topbar-clearance));
  min-height: 44px;
  align-items: center;
  justify-content: center;
  gap: 7px;
  padding-inline: 10px;
  border: 1px solid #e2e5ee;
  border-radius: 10px;
  background: #fff;
  color: #394156;
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
  transition: background-color 140ms, border-color 140ms;
}
.toolbar-button:hover:not([aria-disabled="true"]) {
  border-color: #c9c1ed;
  background: var(--color-brand-50);
  color: var(--color-brand-700);
}
.toolbar-button:focus-visible {
  outline: 2px solid var(--color-brand-600);
  outline-offset: 2px;
}
.toolbar-button[aria-disabled="true"] { cursor: wait; opacity: .65; }
.toolbar-session {
  border-color: #e6e0fc;
  background: var(--color-brand-50);
  color: var(--color-brand-700);
}
@media (min-width: 40rem) {
  .toolbar-button { min-height: 36px; }
}
</style>
