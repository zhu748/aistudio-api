import type { Router } from 'vue-router'
import { getTokenGeneration } from '@/api/client.ts'
import { useAuthStore } from '@/stores/auth.ts'

/** Only return a known, non-login route inside this application. */
export function loginDestination(router: Router, raw: unknown): string {
  if (typeof raw !== 'string' || !raw.startsWith('/') || raw.startsWith('//') || raw.startsWith('/\\')) return '/'
  const target = router.resolve(raw)
  return target.name && target.name !== 'login' ? target.fullPath : '/'
}

export function installSessionGuard(router: Router) {
  let navigation = 0
  router.beforeEach(async (to) => {
    const owner = ++navigation
    // 设置文档标题
    if (to.meta.title && typeof to.meta.title === 'string') {
      document.title = `${to.meta.title} - AI Studio Gateway`
    }

    const authStore = useAuthStore()
    const isPublic = to.meta.public === true

    if (authStore.state === 'unchecked' || authStore.checking || (!isPublic && authStore.shouldRetryCheck())) {
      const session = await authStore.checkAuth()
      // 同一探测可由多次导航共享，只有最后的目的地可以发起重定向。
      if (owner !== navigation) return // Router 自行取消已有后继的导航。
      if (session !== getTokenGeneration()) return false
    }

    if (!isPublic && !authStore.canAccess) {
      return { name: 'login', query: { redirect: to.fullPath } }
    }
    if (to.name === 'login' && authStore.canAccess) return loginDestination(router, to.query.redirect)
  })
}
