<script setup lang="ts">
import { computed } from 'vue'
import { ArrowRight, ArrowRightLeft, UsersRound } from 'lucide-vue-next'
import { useDashboardReturn } from '@/composables/dashboardReturn.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import Button from '@/components/ui/Button.vue'

defineEmits<{ switch: [] }>()
const accounts = useAccountsStore()
const system = useSystemStore()
const { manage, enable } = useDashboardReturn(accounts.activeReady)
const manageLink = manage.link
const enableLink = enable.link
const active = computed(() => accounts.activeAccount)
const label = computed(() => active.value?.email || active.value?.name || active.value?.id)
const placeholder = computed(() => {
  if (accounts.activeStatus === 'empty') return '无激活账号'
  return accounts.activeStatus === 'pending' ? '正在核对激活账号…' : '暂时无法确认激活账号'
})
const pool = computed(() => accounts.poolHealth)
const statuses = computed(() => [
  { text: '调度就绪', count: pool.value.ready, color: 'bg-emerald-500' },
  { text: '模型冷却', count: pool.value.limited, color: 'bg-amber-400' },
  { text: '待验证', count: pool.value.verification, color: 'bg-rose-400' },
  { text: '停用或失效', count: pool.value.disabled + pool.value.expired, color: 'bg-slate-300' },
])
</script>

<template>
  <section class="surface-card flex flex-col p-5">
    <div class="flex items-center justify-between gap-2">
      <h2 class="font-semibold">
        账号状态
      </h2>
      <router-link
        ref="manageLink"
        to="/accounts"
        class="inline-flex items-center gap-1 text-xs font-medium text-brand-700 hover:underline"
        @click.capture="manage.activate"
        @blur="manage.clear"
      >
        管理账号 <ArrowRight class="size-3.5" />
      </router-link>
    </div>
    <p
      v-if="system.rotationError"
      role="alert"
      class="mt-3 text-xs text-amber-800 wrap-anywhere"
    >
      状态刷新失败，数据可能已过期。{{ system.rotationError }}
    </p>
    <template v-if="pool.all">
      <p
        v-if="accounts.listNotice"
        role="status"
        class="mt-3 text-xs text-amber-800"
      >
        {{ accounts.listNotice }}
      </p>
      <div class="mt-4 flex items-baseline gap-2">
        <span class="text-2xl font-semibold tabular-nums">{{ pool.ready ?? '—' }} / {{ pool.all }}</span>
        <span class="text-xs text-slate-500">调度就绪</span>
      </div>
      <p class="mt-1 mb-4 text-xs leading-relaxed text-slate-600">
        有模型冷却就不计入，不检查本地凭据。
      </p>
      <div
        class="flex h-2 overflow-hidden rounded-full bg-slate-100"
        aria-hidden="true"
      >
        <div
          v-for="status in statuses"
          :key="status.text"
          :class="status.color"
          :style="{ width: (status.count ?? 0) / pool.all * 100 + '%' }"
        />
      </div>
      <dl class="my-5 grid grid-cols-2 gap-x-5 gap-y-3 text-xs">
        <div
          v-for="status in statuses"
          :key="status.text"
          class="flex items-center justify-between gap-1"
        >
          <dt class="flex items-center gap-2 text-slate-600">
            <span
              class="size-2 shrink-0 rounded-full"
              :class="status.color"
            />
            {{ status.text }}
          </dt>
          <dd class="font-semibold tabular-nums">
            {{ status.count ?? '—' }}
          </dd>
        </div>
      </dl>
    </template>
    <div
      v-else
      role="status"
      class="my-auto grid justify-items-center gap-2 py-6 text-sm text-slate-500"
    >
      <UsersRound class="size-10 rounded-xl bg-brand-50 p-2.5 text-brand-600" />
      {{ accounts.listNotice || '账号池暂无数据' }}
    </div>

    <div class="mt-auto rounded-xl bg-slate-50 px-4 py-3">
      <div class="flex items-center justify-between gap-1 text-xs text-slate-600">
        当前调度节点
        <Button
          v-if="pool.all > 1"
          size="xs"
          title="切换至下一个可用账号"
          :loading="system.switchingNext"
          @click="$emit('switch')"
        >
          <ArrowRightLeft
            v-if="!system.switchingNext"
            class="size-3"
          />
          切换
        </Button>
      </div>
      <p
        class="mt-2 truncate text-sm font-semibold"
        :title="label"
      >
        <span
          v-if="accounts.activeStatus === 'stale'"
          class="text-xs text-amber-800"
        >上次激活：</span>{{ label || placeholder }}
      </p>
      <p
        v-if="active"
        class="mt-1.5 truncate text-xs text-slate-500"
      >
        u/{{ active.auth_user || '0' }} · {{ active.tier || 'Free' }} · 分组：{{ active.group || 'default' }}
      </p>
      <router-link
        v-else-if="accounts.activeStatus === 'empty'"
        ref="enableLink"
        to="/accounts"
        class="mt-1 inline-flex items-center gap-1 text-xs text-brand-700 hover:underline"
        @click.capture="enable.activate"
        @blur="enable.clear"
      >
        {{ accounts.listReady ? '前往账号凭据池导入或启用账号' : '前往账号凭据池核对' }}
      </router-link>
    </div>
  </section>
</template>
