<script setup lang="ts">
import type { Component } from 'vue'

export interface SegmentedOption {
  value: string
  label: string
  /** 数字角标：countStyle='paren' 显示为「标签 (N)」，'muted' 显示为淡色小字 */
  count?: number
  /** 可选前置图标（lucide 组件） */
  icon?: Component
  /** 图标 class，默认 w-3.5 h-3.5 */
  iconClass?: string
}

interface Props {
  options: SegmentedOption[]
  modelValue: string
  containerClass?: string
  itemClass?: string
  activeClass?: string
  idleClass?: string
  countStyle?: 'paren' | 'muted'
}

withDefaults(defineProps<Props>(), {
  containerClass: '',
  itemClass: '',
  activeClass: '',
  idleClass: '',
  countStyle: 'paren',
})

const emit = defineEmits<{
  'update:modelValue': [value: string]
}>()
</script>

<template>
  <div :class="containerClass || 'flex flex-wrap items-center gap-0.5 rounded-xl bg-slate-100 p-1 text-xs font-medium'">
    <button
      v-for="opt in options"
      :key="opt.value"
      type="button"
      :aria-pressed="modelValue === opt.value"
      :class="[
        itemClass || 'inline-flex items-center justify-center gap-1.5 px-3 py-1.5 rounded-lg transition-colors',
        modelValue === opt.value
          ? activeClass || 'bg-white text-brand-700 font-semibold shadow-xs'
          : idleClass || 'text-slate-500 hover:text-slate-900',
      ]"
      @click="emit('update:modelValue', opt.value)"
    >
      <component
        :is="opt.icon"
        v-if="opt.icon"
        :class="opt.iconClass || 'w-3.5 h-3.5'"
      />
      <span>{{ opt.label }}<template v-if="opt.count !== undefined && countStyle === 'paren'"> ({{ opt.count }})</template></span>
      <span
        v-if="opt.count !== undefined && countStyle === 'muted'"
        class="ml-1 font-mono text-[10px] opacity-70"
      >{{ opt.count }}</span>
    </button>
  </div>
</template>
