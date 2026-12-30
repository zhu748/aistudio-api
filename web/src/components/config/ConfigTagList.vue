<script setup lang="ts">
import { ref, useId } from 'vue'
import { Plus, X } from 'lucide-vue-next'
import FieldHelpTip from './FieldHelpTip.vue'

interface Props {
  modelValue: (string | number)[]
  label: string
  description: string
  placeholder?: string
  suggestions?: { label: string; value: string | number; description?: string }[]
  isNumber?: boolean
  schemaKey?: string
}

const props = withDefaults(defineProps<Props>(), {
  placeholder: '输入并按回车添加…',
  suggestions: () => [],
  isNumber: false,
  schemaKey: '',
})

const emit = defineEmits<{
  'update:modelValue': [val: (string | number)[]]
}>()

const inputVal = ref('')
const fieldId = useId()

function addTag(valToAdd?: string | number) {
  const raw = (valToAdd !== undefined ? String(valToAdd) : inputVal.value).trim()
  if (!raw) return

  const item: string | number = props.isNumber ? Number(raw) : raw
  if (props.isNumber && Number.isNaN(item)) return

  if (!props.modelValue.includes(item)) emit('update:modelValue', [...props.modelValue, item])
  inputVal.value = ''
}

function removeTag(index: number) {
  const list = [...props.modelValue]
  list.splice(index, 1)
  emit('update:modelValue', list)
}

function handleKeydown(e: KeyboardEvent) {
  if (e.key === 'Enter' && !e.isComposing && e.keyCode !== 229) {
    e.preventDefault()
    addTag()
  }
}
</script>

<template>
  <div class="space-y-1.5">
    <div class="flex items-center justify-between gap-2 flex-wrap">
      <div class="flex items-center gap-1 min-w-0">
        <label
          :for="fieldId"
          class="block text-xs font-semibold text-slate-700"
        >
          {{ label }}
        </label>
        <FieldHelpTip
          v-if="schemaKey"
          :schema-key="schemaKey"
        />
      </div>
      <span class="text-[11px] text-slate-400">
        {{ description }}
      </span>
    </div>

    <!-- Active Tag Pills -->
    <div class="flex flex-wrap items-center gap-1.5 min-h-[32px] p-1.5 bg-white border border-slate-200 rounded-lg">
      <span
        v-for="(tag, idx) in modelValue"
        :key="idx"
        class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-xs font-mono font-medium bg-slate-50 text-slate-800 border border-slate-200/80"
      >
        <span>{{ tag }}</span>
        <button
          type="button"
          class="text-slate-400 hover:text-rose-600 rounded p-0.5 transition-colors cursor-pointer"
          :aria-label="`移除 ${tag}`"
          @click="removeTag(idx)"
        >
          <X class="w-3 h-3" />
        </button>
      </span>

      <!-- Input box for custom tag -->
      <div class="flex items-center gap-1 min-w-[120px] flex-1">
        <input
          :id="fieldId"
          v-model="inputVal"
          type="text"
          :placeholder="modelValue.length ? '+ 继续添加' : placeholder"
          class="w-full px-2 py-0.5 text-xs bg-transparent outline-none font-mono text-slate-700 placeholder:text-slate-400"
          @keydown="handleKeydown"
        >
        <button
          v-if="inputVal.trim()"
          type="button"
          class="px-2 py-0.5 text-[11px] bg-brand-50 text-brand-700 hover:bg-brand-100 rounded font-medium shrink-0 cursor-pointer"
          @click="addTag()"
        >
          添加
        </button>
      </div>
    </div>

    <!-- Quick Suggestions -->
    <div
      v-if="suggestions.length"
      class="flex flex-wrap items-center gap-1.5 pt-0.5"
    >
      <span class="text-[10px] text-slate-400 font-semibold uppercase tracking-wider mr-1">快捷添加:</span>
      <button
        v-for="sug in suggestions"
        :key="String(sug.value)"
        type="button"
        :disabled="modelValue.includes(sug.value)"
        class="inline-flex items-center gap-1 px-2 py-0.5 text-[11px] font-mono rounded border transition-all cursor-pointer disabled:opacity-40 disabled:cursor-not-allowed"
        :class="modelValue.includes(sug.value) ? 'bg-slate-100 text-slate-400 border-slate-200' : 'bg-white text-slate-700 border-slate-200 hover:border-brand-300 hover:text-brand-700 hover:bg-brand-50/50'"
        :title="sug.description"
        @click="addTag(sug.value)"
      >
        <Plus
          v-if="!modelValue.includes(sug.value)"
          class="w-3 h-3"
        />
        <span>{{ sug.label }}</span>
      </button>
    </div>
  </div>
</template>
