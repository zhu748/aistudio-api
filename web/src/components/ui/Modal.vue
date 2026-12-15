<script setup lang="ts">
import { watch, onMounted, onUnmounted, ref, nextTick, useId } from 'vue'
import { X } from 'lucide-vue-next'
import { isTopModal, modalStackIndex, setModalScroll } from '@/composables/modalScroll.ts'

interface Props {
  modelValue: boolean
  title?: string
  subtitle?: string
  fallbackFocus?: HTMLElement | (() => void) | null
  focusOwner?: number
  maxWidth?: 'sm' | 'md' | 'lg' | 'xl' | '2xl' | '4xl'
}

const props = withDefaults(defineProps<Props>(), {
  title: '',
  subtitle: '',
  fallbackFocus: null,
  focusOwner: undefined,
  maxWidth: 'md',
})

const emit = defineEmits<{
  'update:modelValue': [value: boolean]
  close: []
  opened: [panel: HTMLElement]
}>()
const titleId = useId()
const noticeHost = ref<HTMLElement | null>(null)
const panel = ref<HTMLElement | null>(null)
let previousFocus: HTMLElement | null = null
let previousOwner: number | undefined

function closeModal() {
  emit('update:modelValue', false)
  emit('close')
}

function isTabStop(node: HTMLElement) {
  // Measuring controls in a closed disclosure can lay out the entire preview
  // and even report a rectangle for a control that cannot take focus.
  return node.tabIndex >= 0 && !node.matches(':disabled') &&
    !node.closest('details:not([open]) > :not(summary)') && node.getClientRects().length > 0
}

function handleKeydown(e: KeyboardEvent) {
  if (!props.modelValue || !isTopModal(titleId)) return
  // 输入法候选窗口先处理 Escape 和 Tab，不关闭弹窗或移动焦点。
  if (e.isComposing || e.keyCode === 229) return
  if (e.key === 'Escape') {
    e.stopImmediatePropagation()
    closeModal()
  } else if (e.key === 'Tab' && panel.value) {
    const dialog = panel.value
    const active = document.activeElement
    const nodes = [
      ...dialog.querySelectorAll<HTMLElement>('button, a[href], input, select, textarea, summary, [tabindex]'),
    ]
    const first = nodes.find(isTabStop)
    const last = nodes.reverse().find(isTabStop)
    // A loading button can become disabled while focused, or send focus back to the body.
    const lostFocus = !dialog.contains(active) || active?.matches(':disabled')
    const atEdge = e.shiftKey ? active === first || active === dialog : active === last
    if (lostFocus || atEdge || !first) {
      e.preventDefault()
      const next = (e.shiftKey ? last : first) ?? dialog
      next.focus()
    }
  }
}

onMounted(() => {
  window.addEventListener('keydown', handleKeydown)
})

function releaseModal() {
  const wasTop = isTopModal(titleId)
  setModalScroll(titleId, false)
  // A reused list can still contain the opener belonging to a different
  // history entry. Focusing it would scroll the new destination away.
  if (wasTop && previousOwner === props.focusOwner) {
    // Responsive views may have replaced the opener with its other layout.
    if (previousFocus?.isConnected) previousFocus.focus()
    else if (previousFocus?.id) document.getElementById(previousFocus.id)?.focus()
    // The opener may have been filtered out. The leaving panel can still hold focus.
    const fallback = props.fallbackFocus
    if (fallback && (document.activeElement === document.body || panel.value?.contains(document.activeElement))) {
      if (typeof fallback === 'function') fallback()
      else fallback.focus()
    }
  }
  previousFocus = null
}

onUnmounted(() => {
  window.removeEventListener('keydown', handleKeydown)
  releaseModal()
})

watch(
  () => props.modelValue,
  (val) => {
    if (val) {
      setModalScroll(titleId, true, () => noticeHost.value)
      previousOwner = props.focusOwner
      previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null
      void nextTick(() => {
        if (isTopModal(titleId) && panel.value) {
          panel.value.focus()
          emit('opened', panel.value)
        }
      })
    } else {
      releaseModal()
    }
  },
  { immediate: true },
)

const widthClasses: Record<string, string> = {
  sm: 'max-w-sm',
  md: 'max-w-md',
  lg: 'max-w-lg',
  xl: 'max-w-xl',
  '2xl': 'max-w-2xl',
  '4xl': 'max-w-4xl',
}
</script>

<template>
  <!-- Teleport keeps mount order; use opener order for both keyboard and paint order. -->
  <Teleport to="body">
    <Transition
      enter-active-class="transition duration-150 ease-out"
      enter-from-class="opacity-0"
      enter-to-class="opacity-100"
      leave-active-class="transition duration-100 ease-in"
      leave-from-class="opacity-100"
      leave-to-class="opacity-0"
    >
      <div
        v-if="modelValue"
        class="fixed inset-0 flex items-center justify-center p-2 sm:p-4 bg-slate-950/45 backdrop-blur-xs overflow-y-auto"
        :style="{ zIndex: 50 + Math.max(0, modalStackIndex(titleId)) }"
        @click.self="closeModal"
      >
        <Transition
          enter-active-class="transition duration-150 ease-out"
          enter-from-class="opacity-0 scale-95 translate-y-1"
          enter-to-class="opacity-100 scale-100 translate-y-0"
          leave-active-class="transition duration-100 ease-in"
          leave-from-class="opacity-100 scale-100 translate-y-0"
          leave-to-class="opacity-0 scale-95 translate-y-1"
        >
          <div
            v-if="modelValue"
            ref="panel"
            role="dialog"
            aria-modal="true"
            :aria-labelledby="titleId"
            tabindex="-1"
            :class="[
              'w-full bg-white rounded-2xl shadow-2xl border border-slate-200/90 flex flex-col overflow-hidden max-h-[calc(100dvh-2rem)] outline-none',
              widthClasses[maxWidth] || 'max-w-md',
            ]"
          >
            <!-- Modal Header -->
            <div class="px-5 py-4 border-b border-slate-100 flex items-center justify-between gap-3 shrink-0">
              <div class="min-w-0">
                <h3
                  :id="titleId"
                  class="text-base font-semibold text-slate-900 break-words"
                >
                  {{ title }}
                </h3>
                <p
                  v-if="subtitle"
                  class="text-xs text-slate-500 mt-0.5 break-all"
                >
                  {{ subtitle }}
                </p>
              </div>
              <button
                type="button"
                aria-label="关闭对话框"
                class="text-slate-500 hover:text-slate-800 shrink-0 p-2 rounded-lg hover:bg-slate-100 transition-colors cursor-pointer"
                @click="closeModal"
              >
                <X class="w-4 h-4" />
              </button>
            </div>

            <!-- Modal Body -->
            <div class="px-4 sm:px-5 py-4 overflow-y-auto overscroll-contain min-h-0">
              <slot />
            </div>

            <div
              ref="noticeHost"
              class="shrink-0"
            />

            <!-- Modal Footer -->
            <div
              v-if="$slots.footer"
              class="px-4 sm:px-5 py-3 bg-slate-50/80 border-t border-slate-100 flex flex-wrap shrink-0 items-center justify-end gap-2.5"
            >
              <slot name="footer" />
            </div>
          </div>
        </Transition>
      </div>
    </Transition>
  </Teleport>
</template>
