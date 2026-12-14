<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { updatesApi, type Deployment, type UpdateInfo } from '@/api/updates.ts'
import Button from '@/components/ui/Button.vue'

const repository = 'https://github.com/zhu748/aistudio-api'
const receiptKey = 'aistudio-update-receipt'
const info = ref<UpdateInfo>()
const pending = ref<Deployment>()
const busy = ref('')
const problem = ref('')
useSettingsCardReady(() => problem.value ? false : info.value ? true : undefined)
const notice = ref('')
const confirmed = ref(false)
const token = ref('')
const check = computed(() => info.value?.check)
const canWrite = window.isSecureContext
const sources = {
  image: '镜像构建时写入',
  render: 'Render 平台提交',
  vcs: 'Go 构建记录',
  declared: '由部署者声明，未经独立核实',
  unknown: '未提供构建信息',
  conflict: '构建与平台信息无效或不一致',
}
const storage = {
  memory: '仅保留在当前服务内存，重启后清除。持久使用请配置部署密钥。',
  sealed: '服务端使用独立密钥加密保存。',
  managed: '由部署密钥管理，不能在面板更改。',
  unavailable: '部署密钥或密文不可用，请检查服务端配置。',
}
const instructions = {
  standalone: '普通 Go 构建、go run、Windows 等未托管程序需备份数据、重新构建并手动切换。仅 Linux amd64 / arm64 专用启动器可自动验证 main 构建。',
  docker: 'Docker / Compose：备份数据卷，核对目标镜像的完整摘要与提交，在宿主机按摘要重新部署。请保留旧摘要以便回滚。',
  render: 'Render：也可在控制台选择 Manual Deploy → Deploy a specific commit。挂载磁盘可能短暂停机；无磁盘时本地数据不会保留。',
}

// Leaving the tab cancels reads, not an already submitted deployment. Its
// provisional receipt stays until the current panel can resolve the outcome.
const reads = new AbortController()
const owner = getTokenGeneration()
const current = () => !reads.signal.aborted && owner === getTokenGeneration()
onScopeDispose(() => reads.abort())

function remember(receipt?: Deployment) {
  if (!current()) return
  pending.value = receipt
  try {
    if (receipt) sessionStorage.setItem(receiptKey, JSON.stringify(receipt))
    else sessionStorage.removeItem(receiptKey)
  } catch { /* 仅用当前页面记住部署回执，不在浏览器保留 GitHub Token。 */ }
}

function restore() {
  try {
    const saved = JSON.parse(sessionStorage.getItem(receiptKey) || 'null')
    if (typeof saved?.target === 'string' && /^[a-f0-9]{40}$/.test(saved.target)) pending.value = saved
  } catch { /* 回执可能不可用，仍可从服务端查询。 */ }
}

async function run(action: string, task: () => Promise<void>) {
  if (!current() || busy.value) return refreshSuperseded
  busy.value = action
  confirmed.value = false
  problem.value = notice.value = ''
  try {
    await task()
    return current() ? true : refreshSuperseded
  } catch (err) {
    if (!current()) return refreshSuperseded
    problem.value = err instanceof ApiError && err.status >= 400 ? err.message : '请求未确认，请检查网络和服务状态。'
    if (info.value) info.value.check = undefined
    return false
  } finally {
    busy.value = ''
  }
}

function receive(result: UpdateInfo) {
  if (!current()) return
  info.value = result
  if (result.pending) remember(result.pending)
  else if (result.mode === 'render' && !pending.value) restore()
}

function load(remote = false) {
  return run(remote ? 'check' : 'load', async () => {
    receive(await (remote ? updatesApi.check(reads.signal) : updatesApi.local(reads.signal)))
  })
}

function save(clear: boolean) {
  const revision = info.value?.revision
  if (!revision || busy.value || !canWrite) return
  const value = clear ? '' : token.value.trim()
  token.value = ''
  return run('save', async () => {
    receive(await updatesApi.token(value, revision))
    notice.value = clear ? '已清除令牌。' : '已保存，请检查更新以验证令牌。'
  })
}

function applyNative() {
  const candidate = check.value?.native
  if (!candidate?.confirmation || !confirmed.value || !canWrite) return
  return run('restart', async () => {
    if (info.value) info.value.check = undefined
    await updatesApi.applyNative(candidate)
    notice.value = '已请求切换至 ' + candidate.tag + '，尚未确认成功。稍后重新登录并读取本机信息，核实版本与启动器结果。'
  })
}

function apply() {
  const candidate = check.value
  if (!candidate?.confirmation || !confirmed.value || pending.value || !canWrite) return
  return run('apply', async () => {
    // Do not repeat a possibly accepted deployment after a timeout or re-login.
    remember({ target: candidate.head, previous: '', state: 'uncertain' })
    if (info.value) info.value.check = undefined
    try {
      remember(await updatesApi.apply(candidate))
    } catch (err) {
      // A proxy's error status alone cannot tell us whether the POST arrived.
      if (err instanceof ApiError && err.status === 409 && err.code === 'update_not_submitted') remember()
      throw err
    }
  })
}

function verify() {
  const receipt = pending.value
  if (!receipt) return
  return run('verify', async () => {
    const result = await updatesApi.verify(receipt, reads.signal)
    if (result === 'pending') notice.value = '尚未确认目标版本已接管，请稍后核验或查看 Render。'
    if (result === 'degraded') problem.value = '已切换，但服务尚未就绪。请检查 Render，必要时回滚。'
    if (result === 'failed') {
      remember()
      problem.value = '部署失败、取消或已停用，请到 Render 查看详情。'
    }
    if (result === 'healthy') {
      const latest = await updatesApi.local(reads.signal)
      receive(latest)
      if (latest.pending) {
        notice.value = '服务端还有待核实的部署，请以当前回执为准。'
        return
      }
      if (latest.commit !== receipt.target) throw new Error('version changed')
      remember()
      notice.value = '已核实目标提交、Render 运行版本、健康和就绪状态。请刷新页面加载新版界面。'
    }
  })
}

onMounted(() => { void load() })
usePageRefresh(() => load())
</script>

<template>
  <section class="space-y-4 text-xs text-slate-600">
    <div class="surface-card space-y-4 rounded-2xl p-4 sm:p-5">
      <div class="flex flex-wrap items-start justify-between gap-3 border-b border-slate-100 pb-4">
        <div>
          <h3 class="text-base font-semibold tracking-tight text-slate-900">
            版本与更新
          </h3>
          <p class="mt-1 text-sm leading-relaxed">
            zhu748/aistudio-api · 手动检查，结果缓存 1 分钟
          </p>
        </div>
        <div class="flex flex-wrap gap-2">
          <Button
            size="sm"
            :disabled="!!busy"
            :loading="busy === 'load'"
            @click="load()"
          >
            读取本机信息
          </Button>
          <Button
            size="sm"
            variant="primary"
            :disabled="!!busy || !info"
            :loading="busy === 'check'"
            @click="load(true)"
          >
            检查更新
          </Button>
        </div>
      </div>
      <template v-if="info">
        <div class="grid gap-3 sm:grid-cols-2">
          <div class="min-w-0 rounded-lg bg-slate-50 p-3 space-y-1">
            <div>当前版本 · {{ info.mode }} · {{ info.platform }}</div>
            <div class="font-mono break-all text-slate-900">
              {{ info.commit || '未知提交' }}
            </div>
            <p>{{ sources[info.source] }}{{ info.modified ? ' · 含本地修改' : '' }}</p>
          </div>
          <div class="min-w-0 rounded-lg bg-slate-50 p-3 space-y-1">
            <div>
              main 最新提交
              <span v-if="check?.head && info.commit && check.head !== info.commit"> · 与当前提交不同</span>
            </div>
            <a
              v-if="check?.head"
              class="font-mono break-all text-brand-700 underline"
              :href="repository + '/commit/' + check.head"
              target="_blank"
              rel="noreferrer"
            >{{ check.head }}</a>
            <p v-else>
              {{ check ? '无法读取' : '尚未检查' }}
            </p>
          </div>
        </div>
        <div
          v-if="info.native"
          class="space-y-1 rounded-lg bg-slate-50 p-3"
          role="status"
        >
          <p v-if="info.native.error">
            {{ info.native.error }}
          </p>
          <template v-else>
            <p>Linux 启动器 · 当前构建 {{ info.native.tag }}</p>
            <p v-if="info.native.outcome === 'updated'">
              最近一次更新已通过版本与进程健康检查。刷新页面加载新版界面。
            </p>
            <p v-if="info.native.outcome === 'rolled_back'">
              最近一次切换失败或中断，已恢复旧版。
            </p>
            <p
              v-if="info.native.cleanup_pending"
              class="text-amber-700"
            >
              有未清理的程序文件，请核实目录权限。启动器下次启动时会重试。
            </p>
          </template>
        </div>
        <div
          v-if="check"
          class="space-y-2"
        >
          <p>
            <span v-if="info.native">Linux · main 最新推送</span>
            <span v-else>GitHub 正式版：{{ check.release ? check.release + ' · ' + check.assets + ' 个附件' : check.release_error }}</span>
            · {{ new Date(check.checked_at).toLocaleString() }}
          </p>
          <p
            v-if="check.reason"
            role="status"
          >
            {{ check.reason }}
          </p>
          <div
            v-if="check.native"
            class="space-y-3 rounded-lg border border-amber-200 bg-amber-50 p-3 text-amber-900"
          >
            <p class="break-all">
              已验证 GitHub 构建来源 · <a
                class="underline"
                :href="repository + '/actions/runs/' + check.native.run_id"
                target="_blank"
                rel="noreferrer"
              >{{ check.native.tag }}</a> · {{ check.native.commit }}
            </p>
            <p>下载并验证程序后将短暂重启，可能中断流式请求。启动检查失败自动恢复旧版；成功后清理旧程序，不删除配置、账号和数据。</p>
            <label class="flex items-start gap-2">
              <input
                v-model="confirmed"
                type="checkbox"
                :disabled="!!busy"
              >
              <span>已备份数据并暂停流量，同意立即下载、验证并重启。</span>
            </label>
            <Button
              size="sm"
              variant="primary"
              :disabled="!!busy || !confirmed || !canWrite"
              @click="applyNative"
            >
              确认更新至 {{ check.native.tag }}
            </Button>
          </div>
          <div
            v-if="check.confirmation && !pending"
            class="space-y-3 p-3 border border-amber-200 bg-amber-50 text-amber-900 rounded-lg"
          >
            <p>
              目标提交已通过
              <a
                :href="repository + '/actions/runs/' + check.run_id"
                class="underline"
                target="_blank"
                rel="noreferrer"
              >构建检查</a>。
              Render 将重新构建该提交，通过健康检查后切换。长连接仍可能中断。
            </p>
            <label class="flex items-start gap-2">
              <input
                v-model="confirmed"
                type="checkbox"
                :disabled="!!busy"
              >
              <span>我确认是无状态服务，已备份所需数据，同意替换为上述提交。临时数据和登录会话将丢失。</span>
            </label>
            <Button
              size="sm"
              variant="primary"
              :disabled="!!busy || !confirmed || !canWrite"
              @click="apply"
            >
              确认在线更新至 {{ check.head.slice(0, 12) }}
            </Button>
          </div>
        </div>
        <div
          v-if="pending"
          class="space-y-2 bg-slate-50 p-3 rounded-lg"
          role="status"
        >
          <p>
            {{ pending.state === 'uncertain' ? '部署结果未知，请勿重复提交' : pending.state === 'queued' ? '已排队' : '已提交，等待验证' }}
            · 目标 {{ pending.target.slice(0, 12) }} {{ pending.id }}
          </p>
          <p v-if="pending.previous">
            上次活动部署：{{ pending.previous }}。如需回滚请在 Render 操作。
          </p>
          <p>切换后可能需要重新登录，再回到此处核验。</p>
          <p v-if="!info.pending">
            先在 Render 核实结果再清除记录。清除记录不会取消部署。
          </p>
          <Button
            size="sm"
            :disabled="!!busy"
            :loading="busy === 'verify'"
            @click="verify"
          >
            核验部署与健康状态
          </Button>
          <Button
            v-if="!info.pending"
            size="sm"
            variant="ghost"
            :disabled="!!busy"
            @click="remember()"
          >
            清除本页待核实记录
          </Button>
        </div>
        <p
          v-if="busy === 'restart'"
          role="status"
        >
          正在下载和验证。如连接中断，请重新登录核实，勿重复提交。
        </p>
        <p class="leading-relaxed">
          {{ info.native ? '跟随 main 最新推送。只有对应的 Linux 构建成功且 GitHub 来源核验通过，才能确认更新。' : instructions[info.mode] }}
          <a
            class="text-brand-700 underline"
            :href="repository + '/blob/main/docs/' + (info.mode === 'standalone' ? 'NATIVE_UPDATE.md' : 'ONLINE_UPDATE.md')"
            target="_blank"
            rel="noreferrer"
          >启用条件与回滚步骤</a>
        </p>
      </template>
      <p
        v-if="problem"
        role="alert"
        class="text-rose-700"
      >
        {{ problem }}
      </p>
      <p
        v-if="notice"
        role="status"
        class="text-emerald-700"
      >
        {{ notice }}
      </p>
    </div>
    <div
      v-if="info"
      class="rounded-xl border border-slate-200 bg-white p-5 shadow-2xs space-y-3"
    >
      <h3 class="font-semibold text-sm text-slate-900">
        GitHub Token（可选） · {{ info.token_set ? '已配置' : '未配置' }}
      </h3>
      <p>用于提高版本检查限额，仅需 Contents 读取权限，核验 Linux 或 Render 构建另需 Actions 读取权限。{{ storage[info.token_source] }}</p>
      <p
        v-if="!canWrite"
        class="text-amber-700"
      >
        请通过 HTTPS 或本机访问。
      </p>
      <div
        v-else-if="['memory', 'sealed'].includes(info.token_source)"
        class="flex flex-wrap items-center gap-2"
      >
        <input
          v-model="token"
          aria-label="GitHub Token"
          type="password"
          autocomplete="new-password"
          placeholder="输入新令牌，不会回显旧值"
          maxlength="512"
          class="min-w-0 flex-auto px-3 py-2 border border-slate-200 rounded-lg"
          :disabled="!!busy"
        >
        <Button
          size="sm"
          :disabled="!!busy || !token.trim()"
          @click="save(false)"
        >
          {{ info.token_set ? '替换令牌' : '保存令牌' }}
        </Button>
        <Button
          v-if="info.token_set"
          size="sm"
          variant="danger"
          :disabled="!!busy"
          @click="save(true)"
        >
          清除令牌
        </Button>
      </div>
    </div>
  </section>
</template>
