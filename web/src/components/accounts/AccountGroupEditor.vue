<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from 'vue'
import { useAccountsStore } from '@/stores/accounts.ts'
import type { Account } from '@/types/accounts.ts'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'

const props = defineProps<{ account: Pick<Account, 'id' | 'name' | 'group'> }>()
const emit = defineEmits<{ close: [] }>()
const store = useAccountsStore()
// 编辑器不随筛选行卸载。核对原始分组，不能拿显示用的 default 代替空值。
const { id, name, group } = props.account
const expected = ref(group)
const original = computed(() => expected.value || 'default')
const draft = ref(original.value)
const current = computed(() => store.accounts.find(a => a.id === id)?.group)
const saving = ref(false)
const failed = ref(false)
const field = ref<HTMLInputElement>()
const target = computed(() => draft.value.trim() || 'default')
const dirty = computed(() => draft.value !== original.value && target.value !== original.value)
const canSave = computed(() => !saving.value && dirty.value && current.value !== undefined && current.value === expected.value)

onMounted(async () => {
  await nextTick()
  if (field.value && field.value.closest('[role="dialog"]') === document.activeElement) field.value.select()
})

function reviewChange() {
  if (saving.value || current.value === undefined) return
  failed.value = false
  if (!dirty.value) draft.value = current.value || 'default'
  expected.value = current.value
  field.value?.focus()
}

async function save() {
  if (!canSave.value) return
  failed.value = false
  saving.value = true
  try {
    if (await store.updateAccountGroup(id, target.value, expected.value)) emit('close')
    else failed.value = true
  } finally {
    saving.value = false
  }
}

function onKeydown(event: KeyboardEvent) {
  if (event.isComposing || event.keyCode === 229) {
    event.stopPropagation() // 选择或取消输入法候选字，不提交或关闭对话框。
    return
  }
  if (event.key === 'Enter') {
    event.preventDefault()
    void save()
  }
}
</script>

<template>
  <Modal
    :model-value="true"
    title="修改账号分组"
    :subtitle="name ? `${name} · ${id}` : id"
    max-width="sm"
    @close="emit('close')"
  >
    <label class="field-label">
      账号分组
      <input
        ref="field"
        v-model="draft"
        class="field-input w-full"
        type="text"
        :readonly="saving"
        placeholder="留空恢复 default"
        @keydown="onKeydown"
      >
    </label>
    <p
      v-if="!saving && current === undefined"
      role="alert"
      class="mt-3 text-xs text-amber-800"
    >
      最新列表中没有此账号，无法保存。
    </p>
    <div
      v-else-if="!saving && current !== expected"
      class="mt-3 space-y-2 text-xs text-amber-800"
    >
      <p
        role="alert"
        class="wrap-anywhere"
      >
        分组已从「{{ expected || '空值' }}」变为「{{ current || '空值' }}」。草稿已保留，请核对后再保存。
      </p>
      <Button
        size="xs"
        @click="reviewChange"
      >
        按最新分组继续编辑
      </Button>
    </div>
    <p
      v-else
      class="mt-2 text-xs text-slate-600 wrap-anywhere"
    >
      当前分组：{{ expected || 'default' }}。留空保存为 default。
    </p>
    <p
      v-if="failed && current === expected"
      role="alert"
      class="mt-2 text-xs text-amber-800"
    >
      未能确认保存结果，草稿已保留。请核对分组后再试。
    </p>
    <template #footer>
      <Button
        size="sm"
        variant="ghost"
        @click="emit('close')"
      >
        {{ saving ? '关闭' : '取消' }}
      </Button>
      <Button
        size="sm"
        variant="primary"
        :loading="saving"
        :disabled="!canSave"
        @click="save"
      >
        保存分组
      </Button>
    </template>
  </Modal>
</template>
