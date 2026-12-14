<script setup lang="ts">
import type { AccountWithStats } from '@/types'
import { useAccountEdit } from './useAccountEdit.ts'
import Modal from '@/components/ui/Modal.vue'
import Button from '@/components/ui/Button.vue'
import ProxyInputField from '@/components/ui/ProxyInputField.vue'
import ProxyCheckRows from '@/components/ui/ProxyCheckRows.vue'
import { PlugZap } from 'lucide-vue-next'

const props = defineProps<{
  modelValue: boolean
  account: AccountWithStats | null
  fallbackFocus: HTMLElement | null
}>()

const emit = defineEmits<{
  'update:modelValue': [val: boolean]
}>()

const {
  inputName, inputProxy, inputNotes, proxyError, saving, testing, checks,
  current, waiting, conflict, reviewChange, composing, startComposition, endComposition, resetCheck, testProxy, handleSave,
} = useAccountEdit(props, () => emit('update:modelValue', false))
</script>

<template>
  <Modal
    :model-value="modelValue"
    :fallback-focus="fallbackFocus"
    title="编辑账号信息与代理"
    :subtitle="account ? `账号 ID: ${account.id} (u/${account.auth_user})` : ''"
    @update:model-value="emit('update:modelValue', $event)"
  >
    <div
      :key="account?.id"
      class="space-y-4"
      @compositionstart="startComposition"
      @compositionend="endComposition"
      @change="endComposition"
    >
      <div class="space-y-1.5">
        <label class="block text-xs font-semibold text-slate-700"> 账号备注名称 </label>
        <input
          v-model="inputName"
          type="text"
          placeholder="例如: 主力账号 (Pro)、备用节点 1"
          class="w-full px-3 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all"
        >
      </div>

      <div class="space-y-1.5">
        <label class="text-xs font-semibold text-slate-700">
          独立出口代理 <span class="text-slate-400 font-normal">(可选)</span>
        </label>
        <div class="flex flex-wrap gap-2 items-start">
          <div class="flex-1 min-w-56">
            <ProxyInputField
              v-model="inputProxy"
              placeholder="留空使用全局代理；支持 socks5://、127.0.0.1:7890 或 turn:host:3478"
              @compositionstart="resetCheck"
            />
          </div>
          <Button
            size="sm"
            :loading="testing"
            :disabled="composing"
            title="先用该代理探测 Google 连通性与出口 IP，通过后再保存"
            @click="testProxy"
          >
            <PlugZap class="w-3.5 h-3.5" />
            <span>测试连通</span>
          </Button>
        </div>
        <p class="text-[11px] text-slate-400 leading-relaxed">
          该账号的模型请求、Cookie 续期与等级探测均走此独立代理；留空则自动回退至全局
          <code class="font-mono">AISTUDIO_PROXY</code>（测试连通留空时同样走全局出口）。
        </p>
        <p
          v-if="proxyError"
          role="alert"
          class="text-[11px] text-rose-700 leading-relaxed"
        >
          {{ proxyError }}
        </p>
        <div
          v-if="testing || checks.length"
          class="grid grid-cols-1 sm:grid-cols-3 gap-2"
        >
          <ProxyCheckRows :checks="checks" />
          <p
            v-if="testing"
            class="col-span-full text-[11px] text-slate-400"
          >
            正在检测 Google 连通性与出口 IP…
          </p>
        </div>
      </div>
      <label class="field-label">账号备注<textarea
        v-model="inputNotes"
        rows="3"
        class="field-input resize-y"
        placeholder="账号用途、维护说明等"
      />
      </label>
      <p
        v-if="!current || waiting"
        role="alert"
        class="text-xs text-amber-800"
      >
        {{ !current ? '最新列表中没有此账号，无法保存。' : '账号资料已变化，正在等待最新列表。草稿已保留。' }}
      </p>
      <div
        v-else-if="conflict"
        :key="conflict.field"
        class="space-y-2 text-xs text-amber-800"
      >
        <p role="alert">
          {{ conflict.label }}已在别处修改。草稿已保留，请核对后再保存。
        </p>
        <p
          v-if="conflict.value !== null"
          class="max-h-24 overflow-auto whitespace-pre-wrap wrap-anywhere"
        >
          最新值：{{ conflict.value }}
        </p>
        <div class="flex flex-wrap gap-2">
          <Button
            size="xs"
            :disabled="composing"
            @click="reviewChange(false)"
          >
            按最新值继续编辑
          </Button>
          <Button
            size="xs"
            :disabled="composing"
            @click="reviewChange(true)"
          >
            使用最新值
          </Button>
        </div>
      </div>
    </div>

    <template #footer>
      <Button
        variant="ghost"
        size="sm"
        @click="emit('update:modelValue', false)"
      >
        {{ saving ? '关闭' : '取消' }}
      </Button>
      <Button
        variant="primary"
        size="sm"
        :disabled="!inputName.trim() || composing || !current || waiting || !!conflict"
        :loading="saving"
        @click="handleSave"
      >
        保存修改
      </Button>
    </template>
  </Modal>
</template>
