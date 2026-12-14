<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from 'vue'
import { validProfileRevision } from '@/api/accounts.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { groupUpgrade, useAccountsStore } from '@/stores/accounts.ts'
import type { Account } from '@/types/accounts.ts'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'

const props = defineProps<{ account: Pick<Account, 'id' | 'name' | 'group' | 'group_revision'> }>()
const emit = defineEmits<{ close: [] }>()
const store = useAccountsStore()
const session = getTokenGeneration()
// 只固定打开时确认的分组及版本。列表轮询可刷新名称，但不能自动授权改动同 ID 的新账号。
const { id, name, group, group_revision } = props.account
const expected = ref(group)
const revision = ref(group_revision)
const original = computed(() => expected.value || 'default')
const draft = ref(original.value)
const current = computed(() => store.accounts.find(a => a.id === id))
const saving = ref(false)
const failed = ref(false)
const field = ref<HTMLInputElement>()
const target = computed(() => draft.value.trim() || 'default')
const dirty = computed(() => draft.value !== original.value && target.value !== original.value)
const changed = computed(() => current.value?.group_revision !== revision.value || current.value?.group !== expected.value)
const canSave = computed(() => !saving.value && dirty.value && store.listReady && validProfileRevision(revision.value) && !changed.value)

onMounted(async () => {
  await nextTick()
  if (field.value && field.value.closest('[role="dialog"]') === document.activeElement) field.value.select()
})

function reviewChange() {
  const row = current.value
  if (saving.value || session !== getTokenGeneration() || !store.listReady || !row || !validProfileRevision(row.group_revision)) return
  failed.value = false
  if (!dirty.value) draft.value = row.group || 'default'
  expected.value = row.group
  revision.value = row.group_revision
  field.value?.focus()
}

async function save() {
  if (!canSave.value || !revision.value || session !== getTokenGeneration()) return
  failed.value = false
  saving.value = true
  try {
    if (await store.updateAccountGroup(id, target.value, revision.value)) emit('close')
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
    max-width="sm"
    @close="emit('close')"
  >
    <p
      class="mb-3 max-h-24 overflow-y-auto text-xs text-slate-600 wrap-anywhere"
      tabindex="0"
    >
      {{ current?.name ?? name }} · ID：{{ id }}
      <template v-if="current">
        · 子账号 {{ current.auth_user }}
        <template v-if="current.email">
          · {{ current.email }}
        </template>
      </template>
    </p>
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
      v-if="!saving && !store.listReady"
      role="alert"
      class="mt-3 text-xs text-amber-800"
    >
      未读到最新账号列表，暂时无法保存。草稿已保留。
    </p>
    <p
      v-else-if="!saving && !current"
      role="alert"
      class="mt-3 text-xs text-amber-800"
    >
      最新列表中没有此账号，无法保存。
    </p>
    <p
      v-else-if="!saving && !validProfileRevision(current?.group_revision)"
      role="alert"
      class="mt-3 text-xs text-amber-800"
    >
      {{ groupUpgrade }}
    </p>
    <div
      v-else-if="!saving && changed && current"
      :key="current.group_revision"
      class="mt-3 space-y-2 text-xs text-amber-800"
    >
      <p
        role="alert"
        class="wrap-anywhere"
      >
        账号或分组已变化，可能已重新导入。当前分组：「{{ current.group || '空值' }}」。草稿已保留，请核对上方账号后再保存。
      </p>
      <Button
        size="xs"
        @click="reviewChange"
      >
        按最新账号和分组继续编辑
      </Button>
    </div>
    <p
      v-else
      class="mt-2 text-xs text-slate-600 wrap-anywhere"
    >
      当前分组：{{ expected || 'default' }}。留空保存为 default。
    </p>
    <p
      v-if="failed && store.listReady && !changed"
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
