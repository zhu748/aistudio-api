<script setup lang="ts">
import { computed, ref } from 'vue'
import { useRouter, useRoute } from 'vue-router'
import { loginDestination } from '@/router/sessionGuard.ts'
import { useAuthStore } from '@/stores/auth.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ToastContainer from '@/components/ui/ToastContainer.vue'
import GatewayMark from '@/components/layout/GatewayMark.vue'
import { Lock, Eye, EyeOff, ArrowRight, AlertCircle } from 'lucide-vue-next'

const router = useRouter()
const route = useRoute()
const authStore = useAuthStore()
const toast = useToastStore()

const inputToken = ref('')
const showPassword = ref(false)
const loading = ref(false)
const errorMsg = ref('')
const usesApiKey = computed(() => authStore.mode === 'api_key')
const protocolLabels = ['Gemini', 'OpenAI', 'Claude']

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
    errorMsg.value = usesApiKey.value ? '请输入 API Key' : '请输入控制台访问密码'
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
      errorMsg.value = usesApiKey.value ? 'API Key 校验失败，请检查输入的凭据' : '管理密码校验失败，请检查 AISTUDIO_WEB_PASSWORD 配置'
    } else {
      errorMsg.value = result === 'limited' ? '登录请求过于频繁，请稍后重试' : '暂时无法登录，请确认网关服务在线后重试'
    }
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <main class="signin-shell grid min-h-dvh place-items-center p-3 sm:p-6 lg:p-10">
    <ToastContainer />
    <div class="signin-card">
      <section
        class="signin-brand"
        aria-labelledby="signin-brand-name"
      >
        <div class="relative z-10 flex items-center gap-3.5">
          <GatewayMark class="h-11 w-11" />
          <div>
            <p
              id="signin-brand-name"
              class="text-lg font-semibold tracking-tight text-white sm:text-xl"
            >
              AI Studio Gateway
            </p>
            <p class="mt-1 font-mono text-[10px] font-semibold tracking-[.16em] text-violet-200">
              MANAGEMENT CONSOLE
            </p>
          </div>
        </div>

        <div class="relative z-10 hidden max-w-xs pt-12 md:block">
          <p class="text-[32px] font-semibold leading-tight tracking-tight text-white">
            一个网关，<br>管理多个模型接口
          </p>
          <p class="mt-4 text-sm leading-relaxed text-violet-100/85">
            统一管理账号、监控调用并查看协议配置。
          </p>
        </div>

        <div class="relative z-10 mt-4 flex flex-wrap gap-2 md:mt-auto">
          <span
            v-for="protocol in protocolLabels"
            :key="protocol"
            class="rounded-full border border-violet-200/25 bg-violet-200/10 px-2.5 py-1 font-mono text-[11px] font-medium text-violet-100"
          >{{ protocol }}</span>
        </div>

        <svg
          class="signin-circuit"
          viewBox="0 0 430 360"
          fill="none"
          aria-hidden="true"
        >
          <path
            d="M35 365V248l102-53V71M111 365V264l102-53V81l95-52M183 365v-60l125-65V106M253 365v-41l131-68V138l91-49M213 144l54-28V61M308 207l30-16v-67"
            stroke="#bfb3ff"
            stroke-width="1.2"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
          <g fill="#ded5ff">
            <circle
              cx="137"
              cy="71"
              r="3"
            />
            <circle
              cx="308"
              cy="29"
              r="3"
            />
            <circle
              cx="308"
              cy="106"
              r="3"
            />
            <circle
              cx="267"
              cy="61"
              r="3"
            />
            <circle
              cx="338"
              cy="124"
              r="3"
            />
            <circle
              cx="384"
              cy="138"
              r="3"
            />
          </g>
          <path
            d="m213 191 26 14v28l-26 14-26-14v-28l26-14Z"
            fill="#6554df"
            stroke="#e9e1ff"
            stroke-width="1.5"
          />
          <path
            d="m187 205 26 14 26-14m-26 14v28"
            stroke="#e9e1ff"
            stroke-width="1.5"
            stroke-linejoin="round"
          />
        </svg>
      </section>

      <section
        class="signin-form"
        aria-labelledby="signin-heading"
      >
        <div class="w-full max-w-sm">
          <p class="mb-3 inline-flex rounded-full bg-brand-50 px-3 py-1 text-xs font-semibold text-brand-700">
            控制台登录
          </p>
          <h1
            id="signin-heading"
            class="text-3xl font-bold leading-tight tracking-tight text-slate-950"
          >
            登录管理控制台
          </h1>
          <p class="mt-2 text-sm leading-relaxed text-slate-600">
            {{ authStore.state === 'unconfigured' ? '配置服务端凭据后即可登录。' : usesApiKey ? '使用控制台授权的 API Key 登录。' : '使用服务端设置的管理密码登录。' }}
          </p>

          <!-- 探测失败不能被呈现为凭据错误。 -->
          <div
            v-if="authStore.state === 'unavailable' || authStore.state === 'unconfigured' || authStore.checking"
            class="mt-5 flex items-start gap-2.5 rounded-xl border border-amber-200 bg-amber-50 p-3.5 text-sm leading-relaxed text-amber-950"
          >
            <AlertCircle
              class="mt-0.5 h-4 w-4 shrink-0"
              aria-hidden="true"
            />
            <div>
              <p
                v-if="authStore.state === 'unconfigured'"
                role="status"
              >
                服务端尚未配置访问凭据。请设置管理密码或 API Key 后重新验证。
              </p>
              <p
                v-else
                role="status"
              >
                {{ authStore.token ? '暂时无法验证已保存的会话。重试时无需重新输入密码。' : '暂时无法确认是否需要登录，请稍后重试。' }}
              </p>
              <button
                type="button"
                class="mt-2 cursor-pointer rounded-sm font-semibold underline underline-offset-2 disabled:cursor-wait disabled:opacity-70"
                :disabled="loading || authStore.checking"
                @click="retrySession"
              >
                {{ authStore.checking ? '正在验证…' : '重试验证' }}
              </button>
            </div>
          </div>

          <div
            v-if="errorMsg"
            id="signin-error"
            role="alert"
            class="mt-5 flex items-start gap-2.5 rounded-xl border border-rose-200 bg-rose-50 p-3.5 text-sm leading-relaxed text-rose-900"
          >
            <AlertCircle
              class="mt-0.5 h-4 w-4 shrink-0"
              aria-hidden="true"
            />
            <span>{{ errorMsg }}</span>
          </div>

          <form
            v-if="authStore.state !== 'unconfigured'"
            class="mt-6 space-y-5"
            @submit.prevent="handleLogin"
          >
            <div>
              <label
                for="signin-credential"
                class="mb-2 block text-sm font-semibold text-slate-800"
              >
                {{ usesApiKey ? '控制台 API Key' : '管理访问密码' }}
              </label>
              <div class="relative">
                <Lock
                  class="pointer-events-none absolute top-1/2 left-3 h-4 w-4 -translate-y-1/2 text-slate-500"
                  aria-hidden="true"
                />
                <input
                  id="signin-credential"
                  v-model="inputToken"
                  :type="showPassword ? 'text' : 'password'"
                  :placeholder="usesApiKey ? '输入 API Key' : '输入管理密码'"
                  :aria-describedby="errorMsg ? 'signin-error' : undefined"
                  autocomplete="current-password"
                  autocapitalize="none"
                  spellcheck="false"
                  class="field-input signin-credential min-h-12 w-full font-mono"
                >
                <button
                  type="button"
                  :aria-label="showPassword ? '隐藏凭据' : '显示凭据'"
                  aria-controls="signin-credential"
                  class="absolute top-1/2 right-1 grid h-10 w-10 -translate-y-1/2 cursor-pointer place-items-center rounded-lg text-slate-600 hover:bg-slate-100 hover:text-slate-900"
                  @click="showPassword = !showPassword"
                >
                  <EyeOff
                    v-if="showPassword"
                    class="h-4 w-4"
                    aria-hidden="true"
                  />
                  <Eye
                    v-else
                    class="h-4 w-4"
                    aria-hidden="true"
                  />
                </button>
              </div>
            </div>

            <Button
              type="submit"
              variant="brand"
              size="lg"
              class="min-h-12 w-full justify-center"
              :loading="loading"
              :disabled="authStore.checking || !inputToken.trim()"
            >
              <span>进入控制台</span>
              <ArrowRight
                v-if="!loading"
                class="h-4 w-4"
                aria-hidden="true"
              />
            </Button>
          </form>
        </div>
      </section>
    </div>
  </main>
</template>

<style scoped>
.signin-shell {
  background:
    radial-gradient(ellipse at 15% 10%, #ede8ff 0%, transparent 42%),
    var(--bg-canvas);
}
.signin-card {
  display: grid;
  width: min(100%, 960px);
  overflow: hidden;
  border: 1px solid #e1dff0;
  border-radius: 22px;
  background: white;
  box-shadow: 0 18px 56px rgb(43 34 107 / 10%);
}
.signin-brand {
  position: relative;
  display: flex;
  min-width: 0;
  flex-direction: column;
  overflow: hidden;
  padding: 22px;
  background:
    radial-gradient(ellipse at 100% 105%, #3d2d76 0, transparent 68%),
    linear-gradient(125deg, #17162f, #252048);
}
.signin-circuit {
  position: absolute;
  right: -36px;
  bottom: -70px;
  width: 80%;
  min-width: 290px;
  pointer-events: none;
  opacity: .42;
}
.signin-form {
  display: grid;
  min-width: 0;
  place-items: center;
  padding: 28px 22px 32px;
}
.signin-credential { padding-inline: 2.5rem; font-size: 1rem; }
@media (min-width: 48rem) {
  .signin-credential { font-size: .875rem; }
  .signin-card { grid-template-columns: minmax(0, .95fr) minmax(0, 1.05fr); min-height: 480px; }
  .signin-brand { padding: 32px; }
  .signin-circuit { right: -18px; bottom: -25px; width: 80%; }
  .signin-form { padding: 40px 34px; }
}
</style>
