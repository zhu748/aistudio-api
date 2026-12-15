<script setup lang="ts">
import { computed, inject, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ArrowUpRight, Cable, Network, RefreshCw, Save, Users } from 'lucide-vue-next'
import { operationsApi, type ProxyStatus, type ProxyCheck, type ProxyAccount } from '@/api/operations.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ProxyInputField from '@/components/ui/ProxyInputField.vue'
import SettingsCardHeader from '@/components/settings/SettingsCardHeader.vue'
import ProxyCheckRows from '@/components/ui/ProxyCheckRows.vue'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { proxyOverviewKey, proxyWritePhase, useProxyScroll } from '@/composables/proxyOverview.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { errorMessage } from '@/utils/errors.ts'

const toast = useToastStore()
// A successful read replaces the entire response. No defaults imply a known route.
const status = shallowRef<ProxyStatus>()
const proxy = ref('')
const loading = ref(true)
const testing = ref('')
const checks = ref<ProxyCheck[]>([])
const checkedProxy = ref('')
const error = ref('')

/** 出口分组：同一有效出口（含「直连」）聚合为一行，避免多账号共用
 * 一条代理时表格里出现大量重复行；enabledCount 供徽标展示，
 * probeAccountId 取组内首个启用账号用于实际路由诊断。 */
interface ExitGroup {
  key: string
  proxy: string
  sources: Set<string>
  accounts: ProxyAccount[]
  enabledCount: number
  probeAccountId: string
}

const exitGroups = computed<ExitGroup[]>(() => {
  const groups = new Map<string, ExitGroup>()
  for (const account of status.value?.accounts ?? []) {
    const key = account.proxy || '__direct__'
    let group = groups.get(key)
    if (!group) {
      group = {
        key,
        proxy: account.proxy,
        sources: new Set<string>(),
        accounts: [],
        enabledCount: 0,
        probeAccountId: '',
      }
      groups.set(key, group)
    }
    group.sources.add(account.source)
    group.accounts.push(account)
    if (account.enabled) {
      group.enabledCount += 1
      if (!group.probeAccountId) group.probeAccountId = account.account_id
    }
  }
  return [...groups.values()]
})

const totalAccounts = computed(() => status.value?.accounts.length ?? 0)

const reads = useReadOwner()
const slot = inject(proxyOverviewKey, null)
const { editor, activateEditor, clearEditor } = useProxyScroll(
  slot?.scroll, () => loading.value ? undefined : !!status.value && !error.value,
)
const session = getTokenGeneration()
const phase = proxyWritePhase(slot, session)
const saving = computed(() => phase.value !== 'idle')
let attached = true
const active = () => attached && session === getTokenGeneration()
const last = slot?.last
const age = last ? Date.now() - last.readAt : Infinity
const previous = last?.session === session && age >= 0 && age < 120_000 ? last : undefined
if (slot && !previous) slot.last = undefined
let readAt = 0

// Save only on departure: a late response from a closed view cannot repopulate the slot.
onBeforeUnmount(() => {
  attached = false
  submittedFields = undefined
  if (!slot || !status.value || session !== getTokenGeneration()) return
  slot.last = {
    session, readAt, configured: !!status.value.global_proxy, bridge: status.value.bridge?.available,
    accounts: totalAccounts.value, exits: exitGroups.value.length,
  }
})

const stale = computed(() => !!(status.value || previous) && (loading.value || !!error.value))
const unknown = computed(() => loading.value ? '正在读取…' : '暂时无法读取')
const outlet = computed(() => {
  if (status.value) return status.value.global_proxy || '直连'
  if (previous) return previous.configured ? '已配置代理' : '直连'
  return unknown.value
})
const bridge = computed(() => status.value ? status.value.bridge?.available : previous?.bridge)
const routeSummary = computed(() => {
  if (!stale.value) return '按有效出口聚合'
  const accounts = status.value ? totalAccounts.value : previous?.accounts
  const exits = status.value ? exitGroups.value.length : previous?.exits
  return `上次读取：${accounts} 个账号，${exits} 个出口`
})

function sourceLabel(source: string) {
  return source === 'account' ? '账号独立' : source === 'global' ? '继承全局' : '直连'
}

function groupSourceLabel(group: ExitGroup) {
  return [...group.sources].map(sourceLabel).join(' + ')
}

async function load(): Promise<boolean | typeof refreshSuperseded> {
  if (!active() || phase.value === 'writing') return refreshSuperseded
  const signal = reads.begin()
  if (!signal) return refreshSuperseded
  const current = () => active() && reads.owns(signal)
  loading.value = true
  error.value = ''
  try {
    const next = await operationsApi.proxies(signal)
    if (!current()) return refreshSuperseded
    // Empty bodies and malformed rows are not evidence of a direct or empty route.
    if (typeof next?.global_proxy !== 'string' || typeof next.signer !== 'string'
      || (next.bridge != null && (typeof next.bridge.available !== 'boolean' || !Array.isArray(next.bridge.instances)))
      || !Array.isArray(next.accounts) || !next.accounts.every(row =>
        typeof row?.account_id === 'string' && typeof row.name === 'string' && typeof row.enabled === 'boolean'
        && typeof row.proxy === 'string' && (row.source === 'account' || row.source === 'global' || row.source === 'direct'))) {
      throw new Error('出口状态数据不完整，请刷新重试。')
    }
    readAt = Date.now()
    status.value = next
    phase.value = 'idle'
    return true
  } catch (err) {
    if (!current()) return refreshSuperseded
    error.value = errorMessage(err, '加载失败')
    if (saving.value) error.value += ' 请先刷新核对当前配置，再手动保存。'
    return false
  } finally {
    if (current()) loading.value = false
    reads.finish(signal)
  }
}

// 父级的 proxy 已经去掉空白、合并了协议；只有原始控件能区分同值的新编辑。
type DraftField = HTMLInputElement | HTMLSelectElement
let submittedFields: Map<DraftField, string> | undefined

function onDraftEdit({ target }: Event) {
  const field = target as DraftField
  if (submittedFields?.has(field) && submittedFields.get(field) !== field.value) {
    submittedFields = undefined
  }
}

async function save({ currentTarget }: SubmitEvent) {
  if (!active() || saving.value) return
  const fields = (currentTarget as HTMLFormElement).querySelectorAll<DraftField>('input, select')
  submittedFields = new Map(Array.from(fields, field => [field, field.value] as const))
  const known = !!status.value && !loading.value && !error.value
  reads.cancel()
  phase.value = 'writing'
  loading.value = true
  error.value = ''
  try {
    const result = await operationsApi.saveProxy(proxy.value.trim())
    if (typeof result?.note !== 'string' || !result.note.trim() || ('ok' in result && result.ok !== true))
      throw new Error('未能确认保存结果')
    if (active()) {
      toast.success(result.note)
      if (submittedFields) proxy.value = ''
    }
  } catch (err) {
    if (active()) {
      toast.error(errorMessage(err, '保存失败'))
      // Only a definite input rejection can keep this form's known snapshot.
      if (known && err instanceof ApiError && err.status === 400) {
        phase.value = 'idle'
        loading.value = false
        return
      }
    }
  } finally {
    submittedFields = undefined
  }
  if (session !== getTokenGeneration()) return
  phase.value = 'verify'
  if (attached) await load()
}

async function test(accountId = '', draft = false) {
  testing.value = draft ? 'draft' : accountId || 'global'
  checks.value = []
  try {
    const result = await operationsApi.testProxy(
      accountId ? { account_id: accountId } : draft ? { proxy_url: proxy.value.trim() } : {},
    )
    checks.value = result.checks
    checkedProxy.value = result.effective_proxy || result.proxy || '直连'
  } catch (err) {
    toast.error(errorMessage(err, '诊断失败'))
  } finally {
    testing.value = ''
  }
}

/** 按出口组诊断：优先用组内启用账号，全停用时回退组内首个账号由服务端按 account_id 解析完整代理凭据。 */
async function testGroup(group: ExitGroup) {
  const targetAccountId = group.probeAccountId || group.accounts[0]?.account_id || ''
  testing.value = group.key
  checks.value = []
  try {
    const result = await operationsApi.testProxy(
      targetAccountId
        ? { account_id: targetAccountId }
        : group.proxy
          ? { proxy_url: group.proxy }
          : {},
    )
    checks.value = result.checks
    checkedProxy.value = result.effective_proxy || result.proxy || group.proxy || '直连'
  } catch (err) {
    toast.error(errorMessage(err, '诊断失败'))
  } finally {
    testing.value = ''
  }
}

onMounted(() => {
  // When returning during a PUT, wait for its outcome instead of reading
  // pre-write data. Only the mounted page verifies, even after another trip.
  if (phase.value === 'writing') watch(phase, load, { once: true })
  else void load()
})
function refresh() {
  return saving.value && loading.value ? refreshSuperseded : load()
}
usePageRefresh(refresh)
</script>

<template>
  <div class="min-w-0 space-y-5">
    <section class="surface-card space-y-4 rounded-2xl p-4 sm:p-5">
      <header class="flex flex-wrap items-start justify-between gap-3 border-b border-slate-100 pb-4">
        <div class="flex min-w-0 items-start gap-3">
          <span class="grid size-9 shrink-0 place-items-center rounded-xl bg-brand-50 text-brand-600">
            <Network
              class="size-4.5"
              aria-hidden="true"
            />
          </span>
          <div class="min-w-0">
            <h2 class="text-base font-semibold tracking-tight text-slate-900">
              全局代理
            </h2>
            <p
              role="status"
              class="mt-0.5 text-sm text-slate-600"
            >
              {{ stale ? '上次读取' : '当前出口' }}：<code class="break-all font-mono font-medium text-slate-900">{{ outlet }}</code>
              <span
                v-if="stale"
                :class="{ 'text-rose-700': error }"
              > · {{ loading ? '正在更新…' : '刷新失败' }}</span>
            </p>
          </div>
        </div>
        <Button
          :loading="loading"
          @click="refresh"
        >
          <RefreshCw
            class="size-3.5"
            aria-hidden="true"
          />
          刷新
        </Button>
      </header>

      <form
        class="space-y-3"
        @input="onDraftEdit"
        @change="onDraftEdit"
        @submit.prevent="save"
      >
        <fieldset class="min-w-0 space-y-2">
          <legend class="text-sm font-semibold text-slate-900">
            修改全局代理
          </legend>
          <div class="flex flex-wrap items-start gap-2">
            <div class="w-full min-w-0 sm:w-auto sm:flex-[1_1_17rem]">
              <ProxyInputField
                v-model="proxy"
                placeholder="输入完整新地址；留空保存为直连。粘贴自动识别类型"
              />
            </div>
            <Button
              :loading="testing === 'draft'"
              :disabled="!!testing"
              @click="test('', true)"
            >
              测试输入
            </Button>
            <Button
              type="submit"
              variant="primary"
              :disabled="saving"
              :loading="saving && loading"
            >
              <Save
                class="size-3.5"
                aria-hidden="true"
              />
              {{ phase === 'writing' ? '保存中' : saving && loading ? '核对中' : '保存' }}
            </Button>
          </div>
        </fieldset>
        <p class="text-xs leading-relaxed text-slate-600">
          支持 HTTP、HTTPS、SOCKS5 与 TURN / TURNS / SSTP（后三者由桥接器转换为本地 SOCKS5，修改立即生效，账号独立代理优先；重启时环境变量配置优先）。
        </p>
      </form>

      <div class="flex flex-col gap-3 rounded-xl border border-slate-100 bg-slate-50 p-3.5 sm:flex-row sm:items-start sm:justify-between">
        <dl class="grid min-w-0 flex-1 gap-3 text-xs sm:flex sm:flex-wrap sm:gap-x-6">
          <div class="min-w-0">
            <dt class="font-medium text-slate-500">
              签名节点{{ stale && status ? '（上次读取）' : '' }}
            </dt>
            <dd class="mt-1 break-all font-mono text-slate-800">
              {{ status ? status.signer || '—' : unknown }}
            </dd>
          </div>
          <div class="min-w-0">
            <dt class="font-medium text-slate-500">
              TURN/SSTP 桥接器{{ stale ? '（上次读取）' : '' }}
            </dt>
            <dd
              v-if="bridge === undefined"
              class="mt-1 leading-relaxed text-slate-600"
            >
              {{ status || previous ? '未提供状态' : unknown }}
            </dd>
            <dd
              v-else-if="bridge"
              class="mt-1 leading-relaxed text-emerald-800"
            >
              可用<template v-if="status?.bridge?.instances.length">
                （{{ status.bridge.instances.length }} 个运行中）
              </template>
            </dd>
            <dd
              v-else
              class="mt-1 leading-relaxed text-amber-800"
            >
              不可用
            </dd>
          </div>
        </dl>
        <Button
          class="self-start"
          :loading="testing === 'global'"
          :disabled="!!testing"
          @click="test()"
        >
          诊断当前全局出口
        </Button>
      </div>
    </section>

    <div
      v-if="error"
      role="alert"
      class="rounded-xl border border-rose-200 bg-rose-50 p-3 text-sm wrap-anywhere text-rose-700"
    >
      {{ error }}
    </div>

    <section
      v-if="testing || checks.length"
      class="surface-card space-y-4 rounded-2xl p-4 sm:p-5"
      role="status"
    >
      <SettingsCardHeader
        level="h2"
        :icon="Cable"
        :title="testing ? '正在检测 Google 连通性与出口 IP…' : '诊断结果'"
        description="测试不携带账号 Cookie。网络连通性通过后，仍需有效账号和可用签名服务才能完成模型调用。"
      />
      <p
        v-if="!testing"
        class="break-all font-mono text-xs text-slate-700"
      >
        {{ checkedProxy }}
      </p>
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3">
        <ProxyCheckRows
          :checks="checks"
          roomy
        />
      </div>
    </section>

    <section class="surface-card overflow-hidden rounded-2xl">
      <div class="px-4 pt-4 sm:px-5 sm:pt-5">
        <SettingsCardHeader
          level="h2"
          title="账号出口路由"
          :description="routeSummary"
          :icon="Users"
        >
          <template #actions>
            <router-link
              ref="editor"
              to="/accounts"
              class="inline-flex min-h-9 items-center gap-1 rounded-lg px-2 text-sm font-medium text-brand-700 hover:bg-brand-50"
              @click.capture="activateEditor"
              @blur="clearEditor"
            >
              编辑账号代理
              <ArrowUpRight
                class="size-3.5"
                aria-hidden="true"
              />
            </router-link>
          </template>
        </SettingsCardHeader>
      </div>

      <div
        v-if="exitGroups.length"
        class="overflow-x-auto"
        role="region"
        aria-label="账号出口路由表"
        tabindex="0"
      >
        <table class="w-full min-w-112 text-left text-xs">
          <thead class="bg-slate-50 text-slate-600">
            <tr>
              <th
                scope="col"
                class="p-3 pl-4 sm:pl-5"
              >
                有效出口
              </th>
              <th
                scope="col"
                class="whitespace-nowrap p-3"
              >
                来源
              </th>
              <th
                scope="col"
                class="whitespace-nowrap p-3"
              >
                共用账号
              </th>
              <th
                scope="col"
                class="whitespace-nowrap p-3 pr-4 sm:pr-5"
              >
                诊断
              </th>
            </tr>
          </thead>
          <tbody class="divide-y divide-slate-100">
            <tr
              v-for="group in exitGroups"
              :key="group.key"
              class="hover:bg-slate-50/70"
            >
              <td class="max-w-md break-all p-3 pl-4 font-mono sm:pl-5">
                {{ group.proxy || '直连' }}
              </td>
              <td class="p-3">
                {{ groupSourceLabel(group) }}
              </td>
              <td class="p-3">
                <span
                  class="inline-flex items-center gap-1 rounded-md px-2 py-1 font-medium tabular-nums"
                  :class="group.accounts.length > 1 ? 'bg-brand-50 text-brand-700' : 'bg-slate-100 text-slate-600'"
                  :title="group.accounts.map(a => `${a.name}（${a.enabled ? '启用' : '停用'}）`).join('、')"
                >
                  <Users
                    class="size-3 opacity-70"
                    aria-hidden="true"
                  />
                  {{ group.enabledCount }}/{{ group.accounts.length }}
                </span>
              </td>
              <td class="whitespace-nowrap p-3 pr-4 sm:pr-5">
                <Button
                  size="sm"
                  :loading="testing === group.key"
                  :disabled="!!testing && testing !== group.key"
                  @click="testGroup(group)"
                >
                  测试出口
                </Button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div
        v-else
        class="grid place-items-center gap-3 px-4 py-9 text-center text-sm text-slate-600"
      >
        <span class="grid size-10 place-items-center rounded-xl border border-slate-100 bg-slate-50 text-slate-500">
          <Cable
            class="size-4.5"
            aria-hidden="true"
          />
        </span>
        <p role="status">
          {{ loading ? '正在读取账号出口…' : error ? '暂时无法读取账号出口。' : '导入账号后，可在这里查看每个账号的有效出口。' }}
        </p>
      </div>
      <p
        v-if="totalAccounts"
        class="border-t border-slate-100 px-4 py-3 text-xs leading-relaxed text-slate-600 sm:px-5"
      >
        共 {{ totalAccounts }} 个账号聚合为 {{ exitGroups.length }} 个出口；「x/y」表示该出口下启用/总账号数。同一出口测试一次即覆盖全部共用账号。
      </p>
    </section>
  </div>
</template>
