<script setup lang="ts">
import { ref } from 'vue'
import { Plus } from 'lucide-vue-next'
import Button from '@/components/ui/Button.vue'

// Typing a name should not render every existing override on each input.
const emit = defineEmits<{ add: [name: string] }>()
const newModelName = ref('')
const composing = ref(false)

function add(event?: KeyboardEvent) {
  // During composition v-model still holds the previously committed prefix.
  if (composing.value || event?.isComposing || event?.keyCode === 229) return
  event?.preventDefault()
  const name = newModelName.value.trim().toLowerCase().replace(/^models\//, '')
  if (!name) return
  emit('add', name)
  newModelName.value = ''
}
</script>

<template>
  <div class="flex items-center gap-2">
    <input
      v-model="newModelName"
      type="text"
      placeholder="例如: gemini-3.7-flash"
      class="px-3 py-1.5 bg-slate-50 border border-slate-200 rounded-lg text-xs font-mono outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20"
      @compositionstart="composing = true"
      @compositionend="composing = false"
      @blur="composing = false"
      @keydown.enter="add"
    >
    <Button
      variant="primary"
      size="xs"
      :disabled="composing || !newModelName.trim()"
      @click="add()"
    >
      <Plus class="w-3.5 h-3.5" />
      <span>添加覆盖</span>
    </Button>
  </div>
</template>
