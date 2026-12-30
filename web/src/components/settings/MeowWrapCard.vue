<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import type { MeowWrapConfig } from '@/types/system.ts'
import { meowWrapPatch, type MeowWrapForm } from './meowWrapDraft.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import { Sparkles, Save, Info } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const toast = useToastStore()

const current = ref<MeowWrapForm | null>(null)
const draft = ref<MeowWrapForm>({
  enabled: false,
  deep_think: false,
  custom_persona: '',
})
const revision = ref<string | null>(null)
const envOverride = ref('')
const busy = ref(false)
const problem = ref('')
const reconciled = ref(false)
let active = true

useSettingsCardReady(() => current.value ? true : problem.value ? false : undefined)
onScopeDispose(() => { active = false })

const editable = computed(() => !!revision.value && !busy.value)
const changes = computed(() => current.value ? meowWrapPatch(current.value, draft.value) : {})
const canSave = computed(() => editable.value && Object.keys(changes.value).length > 0)

function setEnabled(value: boolean) {
  if (active && editable.value) draft.value.enabled = value
}

function setDeepThink(value: boolean) {
  if (active && editable.value) draft.value.deep_think = value
}

function setCustomPersona(value: string) {
  if (active && editable.value) draft.value.custom_persona = value
}

function accept(res: MeowWrapConfig, keepDraft: boolean) {
  if (typeof res?.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(res.yaml_revision) ||
    typeof res.enabled !== 'boolean' || typeof res.deep_think !== 'boolean' ||
    typeof res.custom_persona !== 'string') {
    throw new Error('未能安全读取小猫套壳配置或版本，请检查 config.yaml 原文后重试')
  }
  const next: MeowWrapForm = {
    enabled: res.enabled,
    deep_think: res.deep_think,
    custom_persona: res.custom_persona,
  }
  const edits = keepDraft && current.value ? meowWrapPatch(current.value, draft.value, next) : {}
  draft.value = { ...next, ...edits }
  current.value = next
  envOverride.value = typeof res.env_override === 'string' ? res.env_override : ''
  revision.value = res.yaml_revision
  problem.value = ''
  reconciled.value = keepDraft
}

async function loadConfig(keepDraft = false) {
  if (!active || busy.value) return
  busy.value = true
  try {
    const res = await systemApi.getMeowWrapConfig()
    if (active) accept(res, keepDraft)
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '获取小猫套壳配置失败')
    }
  } finally { busy.value = false }
}

async function handleSave() {
  if (!active || !canSave.value || !revision.value) return
  busy.value = true
  try {
    const res = await systemApi.updateMeowWrapConfig({ ...changes.value, base_revision: revision.value })
    if (active) {
      accept(res, false)
      toast.success('小猫全局套壳配置已保存')
    }
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '未能确认保存结果')
    }
  } finally { busy.value = false }
}

onMounted(() => { void loadConfig() })
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-5">
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
      <div class="flex items-center gap-2.5">
        <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
          <Sparkles class="w-4 h-4" />
        </div>
        <div>
          <h3 class="font-semibold text-slate-900 text-sm">
            小猫全局人设套壳（纯对话轮次）
          </h3>
          <p class="text-[11px] text-slate-400 mt-0.5">
            以普通 user/model 对话序幕注入小猫之神 SoliUmbra，不声明或强制任何工具调用，原生流式逐字直出
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <Button
          v-if="current && !problem"
          size="sm"
          :disabled="busy"
          @click="loadConfig(canSave)"
        >
          刷新套壳配置
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="busy"
          :disabled="!canSave"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存套壳配置</span>
        </Button>
      </div>
    </div>

    <div
      v-if="problem"
      role="alert"
      class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900"
    >
      <p>{{ problem }}。{{ current ? '草稿已保留，请读取最新配置后核对。' : '未读取有效配置前无法编辑或保存。' }}</p>
      <div class="flex flex-wrap gap-2">
        <Button
          v-if="current"
          size="xs"
          :disabled="busy"
          @click="loadConfig(true)"
        >
          保留修改并读取最新套壳配置
        </Button>
        <Button
          size="xs"
          :disabled="busy"
          @click="loadConfig()"
        >
          {{ current ? '放弃草稿并载入最新值' : '重试读取套壳配置' }}
        </Button>
      </div>
    </div>
    <p
      v-else-if="reconciled"
      role="status"
      class="text-xs text-slate-600"
    >
      {{ canSave ? '已载入最新配置并保留你改动的选项。请核对后再保存。' : '已载入最新配置；当前选项与服务器一致。' }}
    </p>

    <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
      <ConfigSwitch
        :disabled="!editable"
        :model-value="draft.enabled"
        label="全局开启（纯对话轮次，不占用工具调用）"
        description="开启后将客户端 system 指令下放至 <preset_system_instructions> 块，并在头部注入固定 1 轮普通对话序幕；若已设置 AISTUDIO_MEOW_WRAP，环境变量优先"
        @update:model-value="setEnabled"
      />
      <ConfigSwitch
        :disabled="!editable"
        :model-value="draft.deep_think"
        label="大思考 5 步（每轮 <think_nya> 逐段推演）"
        description="开启后在每轮锚点追加「深度大思考模式」：要求 <think_nya> 显式标出 ①…⑤ 五个必答维度（任务定性、事实核对、方案推演、结构编排、成稿自查）并写满千字；仅在套壳开启时生效"
        @update:model-value="setDeepThink"
      />
      <p
        v-if="envOverride"
        class="text-[11px] text-amber-700"
      >
        当前检测到环境变量 <code class="font-mono">AISTUDIO_MEOW_WRAP={{ envOverride }}</code>，运行时开关以环境变量为准。
      </p>
    </div>

    <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-2">
      <label
        for="meow-wrap-custom-persona"
        class="block text-xs font-semibold text-slate-700"
      >
        自定义小猫人设（可选，留空使用内置召唤术）
      </label>
      <textarea
        id="meow-wrap-custom-persona"
        :value="draft.custom_persona"
        :disabled="!editable"
        rows="4"
        placeholder="支持 |小猫之神| / |用户| / |友人| / |模型| 管道角色语法，也支持纯文本；留空使用内置 SoliUmbra 召唤术与口吻分流人设"
        class="w-full px-3 py-2 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
        @input="setCustomPersona(($event.target as HTMLTextAreaElement).value)"
      />
    </div>

    <div class="p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed">
      <Info class="w-4 h-4 text-brand-600 shrink-0 mt-0.5" />
      <div class="space-y-1">
        <p>
          <b>纯对话模式优势</b>：相比工具协议套壳，本模式把伪造序幕改成普通 <code class="font-mono">user/model</code> 对话轮次，
          不声明 <code class="font-mono">context</code> / <code class="font-mono">soliumbra_reply</code>，也不改动客户端工具与 <code class="font-mono">tool_choice</code>；
          正文即时逐字流式返回，且可与下方「抗截断传输」独立叠加。
        </p>
        <p>
          <b>全能助手 + 角色扮演隐身</b>：代码、问答、写作、翻译、分析、角色扮演通用；默认用软萌猫神口吻
          （写代码、改代码、讲代码也照样带「喵~」；只有代码块、命令、路径、JSON、工具参数里的字面内容保持精确）；
          当提示词要求扮演其他角色、指定人称/叙事视角或文风时，自动退居幕后，前台不暴露小猫身份与口癖。
        </p>
        <p>
          <b>小猫思考</b>：回复开头的 <code class="font-mono">&lt;think_nya&gt;…&lt;/think_nya&gt;</code> 会被拆出来当思考栏
          （reasoning），正文照常逐字流式；原生思考会压到该模型最低合法档并隐藏（思考交给 think_nya）。
          全程不声明、不强制任何工具调用。
        </p>
        <p>
          <b>客户端工具</b>：客户端声明的工具与 <code class="font-mono">tool_choice</code> 原样保留，不伪造也不强制；
          有工具时锚点会追加「工具调用规则」——本轮需要工具就必须同一轮真正发起 <code class="font-mono">functionCall</code>，
          不能只写一句「我这就去查」就结束回合。
        </p>
        <p>
          <b>预设请求结构</b>：顶层 systemInstruction 下发预设同款
          <code class="font-mono">SPECIAL INSTRUCTION: think silently if needed. EFFORT LEVEL: 0.</code>
          并附带 SoliUmbra 身份锁与「每轮必须以 <code class="font-mono">&lt;think_nya&gt;</code> 开头」的硬性格式；
          序幕的模型轮次也带一段 <code class="font-mono">&lt;think_nya&gt;</code> 示范，多轮每轮都会重挂序幕与锚点；
          开启「大思考 5 步」后追加预设的 5 个必答维度（①…⑤）。
        </p>
        <p class="text-[11px] text-slate-500">
          图片/视频/音频/TTS/Live/Embedding 等非文本模型、媒体输出、JSON 结构化输出、纯 system 请求及末尾 assistant 预填充会自动跳过。
        </p>
      </div>
    </div>
  </div>
</template>
