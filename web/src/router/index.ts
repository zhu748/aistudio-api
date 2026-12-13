import type { Component } from 'vue'
import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { LayoutDashboard, ListChecks, Network, ScrollText, Sliders, Users } from 'lucide-vue-next'
import { installSessionGuard } from './sessionGuard.ts'

export type RouteGroup = 'overview' | 'observability' | 'management'

declare module 'vue-router' {
  interface RouteMeta {
    title?: string
    subtitle?: string
    public?: boolean
    navigation?: { group: RouteGroup; order: number; icon: Component }
  }
}

const routes: RouteRecordRaw[] = [
  {
    path: '/',
    name: 'dashboard',
    component: () => import('@/views/DashboardView.vue'),
    meta: {
      title: '控制面板',
      subtitle: '查看模型调用、账号健康与配额状态。',
      navigation: { group: 'overview', order: 0, icon: LayoutDashboard },
    },
  },
  {
    path: '/requests',
    name: 'requests',
    component: () => import('@/views/RequestsView.vue'),
    meta: {
      title: '请求记录',
      subtitle: '查询最终结果、重试链路、耗时和关联日志。',
      navigation: { group: 'observability', order: 0, icon: ListChecks },
    },
  },
  {
    path: '/logs',
    name: 'logs',
    component: () => import('@/views/LogsView.vue'),
    meta: {
      title: '模型请求日志',
      subtitle: '查看调用参数、耗时与 Token，按请求关联排查。',
      navigation: { group: 'observability', order: 1, icon: ScrollText },
    },
  },
  {
    path: '/accounts',
    name: 'accounts',
    component: () => import('@/views/AccountsView.vue'),
    meta: {
      title: '账号凭据池',
      subtitle: '管理账号会话、订阅等级与模型冷却状态。',
      navigation: { group: 'management', order: 0, icon: Users },
    },
  },
  {
    path: '/proxies',
    name: 'proxies',
    component: () => import('@/views/ProxiesView.vue'),
    meta: {
      title: '代理与出口',
      subtitle: '管理全局代理与账号出口，检查连通性和出口 IP。',
      navigation: { group: 'management', order: 1, icon: Network },
    },
  },
  {
    path: '/settings',
    name: 'settings',
    component: () => import('@/views/SettingsView.vue'),
    meta: {
      title: '系统与协议配置',
      subtitle: '管理运行参数、客户端密钥、模型映射与版本更新。',
      navigation: { group: 'management', order: 2, icon: Sliders },
    },
  },
  {
    path: '/login',
    name: 'login',
    component: () => import('@/views/LoginView.vue'),
    meta: { public: true, title: '登录' },
  },
  { path: '/:pathMatch(.*)*', redirect: '/' },
]

export const router = createRouter({
  history: createWebHistory(),
  scrollBehavior(to, from, saved) {
    // Query changes keep the current table and filters in view.
    return saved ?? (to.path !== from.path ? { top: 0 } : false)
  },
  routes,
})

installSessionGuard(router)
