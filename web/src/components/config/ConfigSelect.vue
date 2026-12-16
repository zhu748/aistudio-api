<script setup lang="ts">
import FieldHelpTip from './FieldHelpTip.vue'

const props = defineProps<{
  modelValue: string | number | null | undefined
  label: string
  options: { value: string | number | null; label: string }[]
  disabled?: boolean
  schemaKey?: string
}>()

const emit = defineEmits<{
  'update:modelValue': [val: string | number | null]
}>()

function handleChange(e: Event) {
  const raw = (e.target as HTMLSelectElement).value
  if (raw === '__null__') {
    emit('update:modelValue', null)
    return
  }
  const match = props.options.find((opt) => String(opt.value) === raw)
  emit('update:modelValue', match ? match.value : raw)
}
</script>

<template>
  <div class="space-y-1.5">
    <div class="flex items-center justify-between gap-2">
      <div class="flex items-center gap-1 min-w-0">
        <label class="block text-xs font-semibold text-slate-700 truncate">
          {{ label }}
        </label>
        <FieldHelpTip
          v-if="schemaKey"
          :schema-key="schemaKey"
        />
      </div>
    </div>

    <div class="relative">
      <select
        :value="modelValue ?? '__null__'"
        :disabled="disabled"
        class="w-full px-3 py-1.5 bg-white border border-slate-200 rounded-lg text-xs font-mono outline-none focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all cursor-pointer disabled:opacity-50"
        @change="handleChange"
      >
        <option
          v-for="opt in options"
          :key="String(opt.value)"
          :value="opt.value ?? '__null__'"
        >
          {{ opt.label }}
        </option>
      </select>
    </div>
  </div>
</template>
