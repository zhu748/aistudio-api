import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { installSessionGuard } from './sessionGuard.ts'
const LoginView = () => import('@/views/LoginView.vue')
const DashboardView = () => import('@/views/DashboardView.vue')
const AccountsView = () => import('@/views/AccountsView.vue')
const SettingsView = () => import('@/views/SettingsView.vue')
const LogsView = () => import('@/views/LogsView.vue')
const RequestsView = () => import('@/views/RequestsView.vue')
const ProxiesView = () => import('@/views/ProxiesView.vue')

const routes: RouteRecordRaw[] = [
  { path: '/requests', name: 'requests', component: RequestsView, meta: { title: '请求记录' } },
  { path: '/proxies', name: 'proxies', component: ProxiesView, meta: { title: '代理与出口' } },
  {
    path: '/login',
    name: 'login',
    component: LoginView,
    meta: { public: true, title: '登录' },
  },
  {
    path: '/',
    name: 'dashboard',
    component: DashboardView,
    meta: { title: '控制面板' },
  },
  {
    path: '/accounts',
    name: 'accounts',
    component: AccountsView,
    meta: { title: '账号管理' },
  },
  {
    path: '/settings',
    name: 'settings',
    component: SettingsView,
    meta: { title: '系统配置' },
  },
  {
    path: '/logs',
    name: 'logs',
    component: LogsView,
    meta: { title: '运行日志' },
  },
  {
    path: '/:pathMatch(.*)*',
    redirect: '/',
  },
]

export const router = createRouter({
  history: createWebHistory(),
  routes,
})

installSessionGuard(router)
