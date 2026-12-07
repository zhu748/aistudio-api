<script setup lang="ts">
import { ref } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { loginDestination } from '@/router/sessionGuard.ts'
import { useAuthStore } from '@/stores/auth.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ToastContainer from '@/components/ui/ToastContainer.vue'
import { Lock, Eye, EyeOff, ShieldCheck, AlertCircle, Terminal } from 'lucide-vue-next'

const router = useRouter()
const route = useRoute()
const authStore = useAuthStore()
const toast = useToastStore()

const inputToken = ref('')
const showPassword = ref(false)
const loading = ref(false)
const errorMsg = ref('')

function retrySession() {
  if (loading.value || authStore.checking) return
  errorMsg.value = ''
  // 显式重试跳过冷却；目标路由守卫等待同一探测，不在登录页自动循环。
  void authStore.checkAuth()
  void router.replace(loginDestination(router, route.query.redirect))
}

async function handleLogin() {
  if (loading.value || authStore.checking) return
  const token = inputToken.value.trim()
  if (!token) {
    errorMsg.value = authStore.mode === 'api_key' ? '请输入 API Key' : '请输入控制台访问密码'
    return
  }

  errorMsg.value = ''
  loading.value = true

  try {
    const result = await authStore.login(token)
    if (route.name !== 'login' || result === 'superseded') return
    if (result === 'success') {
      toast.success('身份验证通过')
      void router.replace(loginDestination(router, route.query.redirect))
    } else if (result === 'denied') {
      errorMsg.value = authStore.mode === 'api_key' ? 'API Key 校验失败，请检查输入的凭据' : '管理密码校验失败，请检查 AISTUDIO_WEB_PASSWORD 配置'
      toast.error('凭据错误或无权访问')
    } else {
      errorMsg.value = result === 'limited' ? '登录请求过于频繁，请稍后重试' : '暂时无法登录，请确认网关服务在线后重试'
    }
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div class="min-h-screen bg-slate-50 flex flex-col justify-center items-center p-4 sm:p-6">
    <ToastContainer />

    <div class="w-full max-w-sm bg-white rounded-2xl shadow-lg border border-slate-200/90 p-7 sm:p-8">
      <!-- Header / Logo -->
      <div class="flex flex-col items-center text-center mb-6">
        <div class="w-11 h-11 bg-slate-900 text-white rounded-xl flex items-center justify-center mb-3.5 shadow-sm">
          <Terminal class="w-5 h-5 text-brand-400" />
        </div>
        <h1 class="text-lg font-bold text-slate-900 tracking-tight">
          AI Studio Gateway
        </h1>
        <p class="text-xs text-slate-500 mt-1">
          多协议反向代理与凭据调度控制台
        </p>
      </div>

      <!-- 服务不可达提示（L16）：被重定向到登录页但真实原因是后端探测失败时，
           必须明确告知“服务不可达”而非让用户误以为密码错误 -->
      <div
        v-if="authStore.state === 'unavailable' || authStore.state === 'unconfigured' || authStore.checking"
        class="mb-5 p-3 bg-amber-50 border border-amber-200/80 rounded-xl text-xs font-medium text-amber-900 flex items-start gap-2"
      >
        <AlertCircle class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
        <div>
          <p v-if="authStore.state === 'unconfigured'">
            服务端尚未配置访问凭据。请设置管理密码或 API Key 后重新验证。
          </p>
          <p v-else>
            {{ authStore.token ? '暂时无法验证已保存的会话。重试时无需重新输入密码。' : '暂时无法确认是否需要登录，请稍后重试。' }}
          </p>
          <button
            type="button"
            class="mt-2 font-semibold underline"
            :disabled="loading || authStore.checking"
            @click="retrySession"
          >
            {{ authStore.checking ? '正在验证…' : '重试验证' }}
          </button>
        </div>
      </div>

      <!-- Error Alert -->
      <div
        v-if="errorMsg"
        class="mb-5 p-3 bg-rose-50 border border-rose-200/80 rounded-xl text-xs font-medium text-rose-800 flex items-start gap-2"
      >
        <AlertCircle class="w-4 h-4 text-rose-600 shrink-0 mt-0.5" />
        <span>{{ errorMsg }}</span>
      </div>

      <!-- Form -->
      <form
        v-if="authStore.state !== 'unconfigured'"
        class="space-y-4"
        @submit.prevent="handleLogin"
      >
        <div class="space-y-1.5">
          <label class="block text-xs font-semibold text-slate-700">
            {{ authStore.mode === 'api_key' ? '控制台 API Key' : '管理访问密码 (Web Password)' }}
          </label>
          <div class="relative">
            <div class="absolute inset-y-0 left-0 pl-3 flex items-center pointer-events-none text-slate-400">
              <Lock class="w-4 h-4" />
            </div>
            <input
              v-model="inputToken"
              :type="showPassword ? 'text' : 'password'"
              :placeholder="authStore.mode === 'api_key' ? '输入 API Key' : '输入 AISTUDIO_WEB_PASSWORD'"
              autocomplete="current-password"
              autofocus
              class="w-full pl-9 pr-9 py-2.5 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 transition-all font-mono"
            >
            <button
              type="button"
              class="absolute inset-y-0 right-0 pr-3 flex items-center text-slate-400 hover:text-slate-600 transition-colors cursor-pointer"
              @click="showPassword = !showPassword"
            >
              <EyeOff
                v-if="showPassword"
                class="w-4 h-4"
              />
              <Eye
                v-else
                class="w-4 h-4"
              />
            </button>
          </div>
        </div>

        <Button
          type="submit"
          variant="primary"
          size="lg"
          class="w-full justify-center text-xs font-semibold"
          :loading="loading"
          :disabled="authStore.checking || !inputToken.trim()"
        >
          <ShieldCheck class="w-4 h-4" />
          <span>进入控制台</span>
        </Button>
      </form>
    </div>
  </div>
</template>
