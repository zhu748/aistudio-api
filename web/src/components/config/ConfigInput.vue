<script setup lang="ts">
import { useId } from 'vue'
import FieldHelpTip from './FieldHelpTip.vue'

// Forward native range and accessibility attributes to the input, not its wrapper.
defineOptions({ inheritAttrs: false })

interface Props {
  id?: string
  modelValue: string | number | null | undefined
  label: string
  description?: string
  placeholder?: string
  type?: 'text' | 'number'
  disabled?: boolean
  schemaKey?: string
}

const fieldId = useId()
const props = withDefaults(defineProps<Props>(), {
  id: undefined,
  description: '',
  placeholder: '',
  type: 'text',
  disabled: false,
  schemaKey: '',
})

const emit = defineEmits<{
  'update:modelValue': [val: string | null]
}>()

function handleInput(e: Event) {
  const target = e.target as HTMLInputElement
  // Keep the original digits for validation. An unfinished number (e.g. '1e')
  // also has an empty native value, but only an intentional clear emits null.
  const unfinished = props.type === 'number' && target.validity?.badInput
  emit('update:modelValue', unfinished ? '' : target.value || null)
}
</script>

<template>
  <div class="space-y-1.5">
    <div class="flex items-center justify-between gap-2">
      <div class="flex items-center gap-1 min-w-0">
        <label
          :for="id ?? fieldId"
          class="block text-xs font-semibold text-slate-700 truncate"
        >
          {{ label }}
        </label>
        <FieldHelpTip
          v-if="schemaKey"
          :schema-key="schemaKey"
        />
      </div>
      <span
        v-if="description"
        class="text-[11px] text-slate-400 shrink-0"
      >
        {{ description }}
      </span>
    </div>

    <input
      :id="id ?? fieldId"
      v-bind="$attrs"
      :type="type"
      :value="modelValue ?? ''"
      :placeholder="placeholder"
      :disabled="disabled"
      class="w-full px-3 py-1.5 bg-white border border-slate-200 rounded-lg text-xs font-mono outline-none focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all disabled:opacity-50"
      @input="handleInput"
    >
  </div>
</template>
