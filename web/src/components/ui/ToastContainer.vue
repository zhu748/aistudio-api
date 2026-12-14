<script setup lang="ts">
import { computed, type VNode } from 'vue'
import { CheckCircle2, AlertCircle, AlertTriangle, Info, X } from 'lucide-vue-next'
import { topModal } from '@/composables/modalScroll.ts'
import { useToastStore } from '@/stores/toast.ts'

defineProps<{ login?: boolean }>()
const toastStore = useToastStore()
const host = computed(() => topModal()?.host?.())

let previous: HTMLElement | null = null
function trackFocus(event: FocusEvent) {
  if (event.relatedTarget instanceof HTMLElement && event.currentTarget instanceof HTMLElement &&
    event.currentTarget.contains(event.relatedTarget)) return
  previous = event.type === 'focusin' && event.relatedTarget instanceof HTMLElement ? event.relatedTarget : null
}

// Both expiry and manual dismissal remove the button. Don't lose keyboard
// focus (especially in the drawer), or steal it from a different control.
function beforeRemoval({ el }: VNode) {
  if (!(el instanceof HTMLElement) || !el.contains(document.activeElement)) return
  const dialog = el.closest('[role="dialog"]')
  if (previous?.isConnected && (!dialog || dialog.contains(previous))) previous.focus({ preventScroll: true })
  if (el.contains(document.activeElement)) {
    const fallback = dialog?.querySelector<HTMLElement>('button:enabled')
      ?? document.querySelector<HTMLElement>('#gateway-content, #signin-credential')
    fallback?.focus({ preventScroll: true })
  }
}
</script>

<template>
  <Teleport :to="host ?? 'body'">
    <div
      aria-live="polite"
      aria-relevant="additions"
      class="notifications flex flex-col gap-2 overflow-y-auto overscroll-contain"
      :class="host ? 'in-panel' : ['floating', { login }]"
      @focusin="trackFocus"
      @focusout="trackFocus"
    >
      <div
        v-for="toast in toastStore.visible"
        :key="toast.id"
        class="flex shrink-0 items-start gap-2.5 rounded-xl border bg-white p-3 text-xs font-medium text-slate-800"
        :class="{
          'border-emerald-200': toast.type === 'success',
          'border-rose-200': toast.type === 'error',
          'border-amber-200': toast.type === 'warning',
          'border-sky-200': toast.type === 'info',
        }"
        @vue:before-unmount="beforeRemoval"
      >
        <CheckCircle2
          v-if="toast.type === 'success'"
          aria-hidden="true"
          class="mt-0.5 h-4 w-4 shrink-0 text-emerald-500"
        />
        <AlertCircle
          v-else-if="toast.type === 'error'"
          aria-hidden="true"
          class="mt-0.5 h-4 w-4 shrink-0 text-rose-500"
        />
        <AlertTriangle
          v-else-if="toast.type === 'warning'"
          aria-hidden="true"
          class="mt-0.5 h-4 w-4 shrink-0 text-amber-500"
        />
        <Info
          v-else
          aria-hidden="true"
          class="mt-0.5 h-4 w-4 shrink-0 text-sky-500"
        />

        <div
          :id="'notice-' + toast.id"
          class="min-w-0 flex-1 pt-px leading-relaxed wrap-anywhere"
        >
          {{ toast.message }}
        </div>

        <button
          type="button"
          aria-label="关闭通知"
          :aria-describedby="'notice-' + toast.id"
          class="sticky top-1 -m-2 grid h-9 w-9 shrink-0 place-items-center rounded-lg text-slate-500 hover:bg-slate-100 hover:text-slate-800"
          @click="toastStore.remove(toast.id)"
        >
          <X
            class="h-4 w-4"
            aria-hidden="true"
          />
        </button>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.notifications { overflow-anchor: none; }
.floating {
  position: fixed;
  z-index: 35;
  right: 1rem;
  bottom: max(1rem, env(safe-area-inset-bottom));
  width: fit-content;
  max-width: min(24rem, 100% - 2rem);
  max-height: min(40dvh, 100dvh - 6rem);
  border-radius: 0.75rem;
  box-shadow: 0 4px 20px rgb(16 21 40 / 12%);
}
.floating.login {
  top: max(1rem, env(safe-area-inset-top));
  bottom: auto;
  max-height: 25dvh;
}
.in-panel {
  max-height: 20dvh;
  margin-inline: 0.75rem;
}
</style>
