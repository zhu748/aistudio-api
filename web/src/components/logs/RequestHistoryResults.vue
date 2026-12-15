<script setup lang="ts">
import { nextTick, onScopeDispose, onUpdated, ref, useId } from 'vue'
import { ChevronRight, ListChecks } from 'lucide-vue-next'
import type { RequestHistoryRow } from '@/composables/requestHistorySnapshot.ts'
import { linkHit } from '@/composables/accountLink.ts'
import { topModal } from '@/composables/modalScroll.ts'
import Button from '@/components/ui/Button.vue'
import { duration, focusRequestButton, protocolLabels, requestResultClass, requestResultLabel } from '@/utils/requests.ts'

defineProps<{
  rows: RequestHistoryRow[]
  loading: boolean
  confirmedEmpty: boolean
  showingSnapshot: boolean
}>()

const emit = defineEmits<{ show: [row: RequestHistoryRow] }>()

// Match Tailwind xl without mounting a second, hidden set of rows and actions.
const wide = window.matchMedia('(min-width: 80rem)')
const desktop = ref(wide.matches)
const rowPrefix = `${useId()}-request-`
const table = ref<HTMLElement>()
defineExpose({
  rowPrefix,
  table,
  focusRow(id: string) {
    return focusRequestButton(rowPrefix + id)
  },
})

// By the time the media query fires the old table can already be clipped
// to phone width. Observe only the focused action, not every row or scroll.
let tracked: {
  button: HTMLButtonElement
  observer: IntersectionObserver
  input?: AbortController
  ratio?: number
} | undefined
function stopTracking() {
  tracked?.input?.abort()
  tracked?.observer.disconnect()
  tracked = undefined
}
function priorRatio(button: Element | null) {
  if (!tracked || tracked.button !== button) return
  const entry = tracked.observer.takeRecords().at(-1)
  if (entry) tracked.ratio = entry.intersectionRatio
  return tracked.ratio
}

// Only arm correction once the action has actually been seen. A wheel
// event can precede its offscreen record, so give up on input until the
// next focus. Leave the breakpoint observer alone.
function followWidth(button: HTMLButtonElement) {
  let width = window.innerWidth
  const input = new AbortController()
  const options = { signal: input.signal, capture: true, passive: true }
  const cancel = () => input.abort()
  for (const event of ['wheel', 'pointerdown', 'keydown']) window.addEventListener(event, cancel, options)
  window.addEventListener('resize', () => {
    if (width === window.innerWidth) return
    width = window.innerWidth
    if (desktop.value !== wide.matches || button !== document.activeElement || !button.matches(':focus') ||
      document.hidden || topModal() || (window.visualViewport?.scale ?? 1) !== 1 || (priorRatio(button) ?? 0) < 0.5) return
    settlePadding(button)
    if (!linkHit(button)) button.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }, { signal: input.signal })
  return input
}

function trackFocus({ target }: FocusEvent) {
  stopTracking()
  if (!(target instanceof HTMLButtonElement) || !target.id.startsWith(rowPrefix) || !window.IntersectionObserver) return
  const inset = document.querySelector('header.sticky')?.getBoundingClientRect().bottom ?? 0
  const observer = new IntersectionObserver(entries => {
    if (tracked?.observer !== observer) return
    tracked.ratio = entries[entries.length - 1].intersectionRatio
    if (tracked.ratio >= 0.5) tracked.input ??= followWidth(target)
  }, { rootMargin: `${-inset}px 0px 0px`, threshold: 0.5 })
  tracked = { button: target, observer }
  observer.observe(target)
}
onUpdated(() => {
  if (tracked && tracked.button !== document.activeElement) stopTracking()
})

// The reduced-motion rule gives even unanimated padding a tiny transition.
// On a large resize, the browser can scroll to an intermediate column
// width. Settle just the layout padding, outer box first.
function settlePadding(button: HTMLElement) {
  if (typeof CSSTransition === 'undefined' || !window.matchMedia('(prefers-reduced-motion: reduce)').matches) return
  const main = button.closest('main')
  for (const box of [main?.parentElement, main]) {
    for (const animation of box?.getAnimations() ?? []) {
      if (animation instanceof CSSTransition && animation.transitionProperty.startsWith('padding-')) animation.finish()
    }
  }
}

function changeLayout() {
  const button = document.activeElement
  const ratio = priorRatio(button)
  stopTracking()
  desktop.value = wide.matches
  if (!(button instanceof HTMLButtonElement) || !button.id.startsWith(rowPrefix) ||
    !button.matches(':focus') || document.hidden || topModal()) return

  // Keep the same Tab sequence even when the reader has scrolled away.
  const id = button.id
  const preventScroll = ratio === undefined ? !linkHit(button) : ratio < 0.5
  void nextTick(() => {
    if (document.activeElement !== document.body || document.hidden || topModal()) return
    const next = document.getElementById(id)
    if (!next) return
    if (!preventScroll) settlePadding(next)
    next.focus({ preventScroll })
  })
}
wide.addEventListener('change', changeLayout)
onScopeDispose(() => {
  wide.removeEventListener('change', changeLayout)
  stopTracking()
})

function shortId(id: string) {
  return id.length > 16 ? `${id.slice(0, 16)}…` : id
}
</script>

<template>
  <div class="px-4 py-4 sm:px-5">
    <h2
      id="finished-requests-title"
      class="text-sm font-semibold"
    >
      历史请求
    </h2>
    <p
      class="mt-1 text-xs text-slate-600"
      aria-live="polite"
    >
      {{ showingSnapshot && (rows.length || confirmedEmpty)
        ? (loading ? '正在更新，暂时显示上次读取的结果。' : '当前显示上次读取的结果。')
        : '等待交付的记录会显示，但暂不计入看板。' }}
    </p>
  </div>
  <div
    v-if="rows.length && desktop"
    ref="table"
    class="relative overflow-x-auto"
    tabindex="0"
    role="region"
    aria-label="历史请求列表"
    @focusin="trackFocus"
    @focusout="stopTracking"
  >
    <table class="w-full text-sm text-left whitespace-nowrap">
      <thead class="border-y border-slate-100 bg-slate-50/90 text-xs text-slate-600">
        <tr>
          <th
            scope="col"
            class="p-4"
          >
            时间 / 请求 ID
          </th>
          <th
            scope="col"
            class="p-3"
          >
            模型 / 协议
          </th>
          <th
            scope="col"
            class="p-3"
          >
            账号
          </th>
          <th
            scope="col"
            class="p-3"
          >
            结果 / HTTP
          </th>
          <th
            scope="col"
            class="p-3 text-right"
          >
            首包 / 总耗时
          </th>
          <th
            scope="col"
            class="p-3 text-right"
          >
            尝试 / Token
          </th>
          <th
            scope="col"
            class="p-4 text-right"
          >
            操作
          </th>
        </tr>
      </thead>
      <tbody class="divide-y divide-slate-100">
        <tr
          v-for="row in rows"
          :key="row.request_id"
          class="transition-colors hover:bg-brand-50/55 focus-within:bg-brand-50/55"
        >
          <td class="p-4 text-xs">
            {{ new Date(row.started_at * 1000).toLocaleString() }}
            <div
              class="text-slate-500 font-mono mt-1"
              :title="row.request_id"
            >
              {{ shortId(row.request_id) }}
            </div>
          </td>
          <td class="p-3">
            <div
              class="max-w-52 truncate font-mono text-xs font-medium"
              :title="row.model"
            >
              {{ row.model || '未解析' }}
            </div>
            <div class="text-xs text-slate-500 mt-1">
              {{ protocolLabels[row.protocol || ''] || row.protocol || '—' }} ·
              {{ row.is_stream ? '流式' : '非流式' }}
            </div>
          </td>
          <td
            class="p-3 max-w-48 truncate text-xs"
            :title="row.account_name || row.account_id"
          >
            {{ row.account_name || row.account_id || '未调度' }}
          </td>
          <td class="p-3">
            <span
              class="status-pill"
              :class="requestResultClass(row)"
            >{{ requestResultLabel(row) }}</span><span
              class="text-xs text-slate-500 ml-2"
            >{{ row.status_code || '—' }}</span>
          </td>
          <td class="p-3 text-right text-xs tabular-nums">
            {{ duration(row.first_byte_ms) }} / {{ duration(row.elapsed_ms) }}
          </td>
          <td class="p-3 text-right text-xs tabular-nums">
            {{ row.attempt_count }} 次
            <div class="text-slate-500 mt-1">
              {{ row.total_tokens ?? '—' }}
            </div>
          </td>
          <td class="p-4">
            <Button
              :id="rowPrefix + row.request_id"
              class="scroll-m-1"
              size="xs"
              :aria-label="`查看请求 ${row.request_id}`"
              @click="emit('show', row)"
            >
              查看<ChevronRight
                aria-hidden="true"
                class="size-3"
              />
            </Button>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
  <div
    v-else-if="rows.length"
    class="divide-y divide-slate-100 border-t border-slate-100"
    @focusin="trackFocus"
    @focusout="stopTracking"
  >
    <button
      v-for="row in rows"
      :id="rowPrefix + row.request_id"
      :key="row.request_id"
      type="button"
      class="w-full scroll-m-1 cursor-pointer space-y-2.5 p-4 text-left hover:bg-brand-50/55"
      @click="emit('show', row)"
    >
      <div class="flex justify-between items-start gap-3">
        <span class="line-clamp-2 min-w-0 text-sm font-semibold font-mono [overflow-wrap:anywhere]">{{ row.model || '未解析模型' }}</span><span
          class="status-pill shrink-0"
          :class="requestResultClass(row)"
        >{{ requestResultLabel(row) }}</span>
      </div>
      <p class="text-xs text-slate-500 truncate">
        {{ protocolLabels[row.protocol || ''] || row.protocol || '—' }} · {{ row.is_stream ? '流式' : '非流式' }} · {{ row.account_name || row.account_id || '未调度' }}
      </p>
      <div class="flex flex-wrap justify-between gap-2 text-xs text-slate-500">
        <span>{{ new Date(row.started_at * 1000).toLocaleString() }}</span>
        <span>{{ duration(row.elapsed_ms) }} · {{ row.attempt_count }} 次尝试 · {{ row.total_tokens ?? '—' }} Token</span>
      </div>
      <div class="flex items-center justify-between gap-2 text-xs text-brand-700">
        <span class="font-mono">{{ shortId(row.request_id) }}</span>
        <span class="inline-flex items-center gap-1">查看<ChevronRight
          aria-hidden="true"
          class="size-3.5"
        /></span>
      </div>
    </button>
  </div>
  <div
    v-else
    class="flex flex-col items-center border-t border-slate-100 px-6 py-12 text-center"
  >
    <div class="mb-3 grid size-11 place-items-center rounded-xl bg-brand-50 text-brand-700">
      <ListChecks
        aria-hidden="true"
        class="size-5"
      />
    </div>
    <p class="text-sm font-semibold text-slate-800">
      {{ confirmedEmpty ? '当前筛选条件下暂无历史请求' : loading ? '正在加载请求记录…' : '尚未取得当前筛选的请求记录' }}
    </p>
    <p
      v-if="confirmedEmpty"
      class="mt-1.5 text-xs leading-relaxed text-slate-600"
    >
      尝试调整筛选条件，或在新的调用结束后刷新。
    </p>
  </div>
</template>
