import { ref, shallowRef } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { operationsApi, type ProxyCheck, type ProxyTestOptions } from '@/api/operations.ts'
import { useToastStore } from '@/stores/toast.ts'
import { errorMessage } from '@/utils/errors.ts'
import { useReadOwner } from './useReadOwner.ts'

type Source = 'draft' | 'global' | `group:${string}`

function validCheck(check: ProxyCheck) {
  return typeof check?.name === 'string' && check.name.trim().length > 0 && typeof check.ok === 'boolean'
    && Number.isFinite(check.elapsed_ms) && check.elapsed_ms >= 0
    && (check.status_code == null || Number.isInteger(check.status_code))
    && (check.ip == null || typeof check.ip === 'string')
    && (check.error == null || typeof check.error === 'string')
}

// Each page/dialog owns only its diagnostic POST. This scope must not
// cancel a proxy save, a status refresh or an account import.
export function useProxyDiagnostic({ notify = false } = {}) {
  const reads = useReadOwner()
  const session = getTokenGeneration()
  const toast = useToastStore()
  const source = ref<Source>()
  const testing = ref(false)
  const checks = shallowRef<ProxyCheck[]>([])
  const checkedProxy = ref('')

  function reset() {
    reads.cancel()
    source.value = undefined
    testing.value = false
    checks.value = []
    checkedProxy.value = ''
  }

  async function run(options: ProxyTestOptions, target: Source = 'draft') {
    if (testing.value || session !== getTokenGeneration()) return
    const signal = reads.begin()
    if (!signal) return
    const current = () => reads.owns(signal) && session === getTokenGeneration()
    source.value = target
    testing.value = true
    checks.value = []
    checkedProxy.value = ''
    try {
      const result = await operationsApi.testProxy(options, signal)
      if (!current()) return
      // An empty body is neither a direct connection nor an all-pass result.
      if (typeof result?.proxy !== 'string'
        || (result.effective_proxy != null && typeof result.effective_proxy !== 'string')
        || !Array.isArray(result.checks) || !result.checks.length || !result.checks.every(validCheck)
        || ('ok' in result && result.ok !== result.checks.every(c => c.ok))) {
        throw new Error('诊断结果不完整，请重试')
      }
      checkedProxy.value = result.effective_proxy || result.proxy || '直连'
      checks.value = result.checks
      if (notify) {
        const failed = result.checks.filter(c => !c.ok).length
        if (failed) toast.error(`代理连通性测试：${failed}/${result.checks.length} 项未通过`)
        else toast.success('代理连通性测试全部通过')
      }
    } catch (err) {
      if (current()) toast.error(errorMessage(err, '诊断失败'))
    } finally {
      if (current()) testing.value = false
      reads.finish(signal)
    }
  }

  return { source, testing, checks, checkedProxy, run, reset }
}
