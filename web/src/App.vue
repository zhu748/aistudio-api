<script setup lang="ts">
import { computed, watch } from 'vue'
import { useRoute } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import ToastContainer from '@/components/ui/ToastContainer.vue'
import ConfirmDialog from '@/components/ui/ConfirmDialog.vue'
import { useToastStore } from '@/stores/toast.ts'
import { useAuthStore } from '@/stores/auth.ts'

const route = useRoute()
const authStore = useAuthStore()
const toast = useToastStore()
// Discard the outgoing page's messages before login/logout reports its result.
watch(() => authStore.canAccess, () => toast.clear(), { flush: 'sync' })
// 初始导航完成前 matched 为空；退出/失效后也不再挂载管理布局和轮询。
const isLoginPage = computed(() => route.meta.public === true)
</script>

<template>
  <div class="min-h-dvh">
    <ConfirmDialog />
    <router-view v-if="isLoginPage" />
    <AppLayout v-else-if="route.matched.length && authStore.canAccess">
      <router-view />
    </AppLayout>
    <div
      v-else-if="!route.matched.length"
      role="status"
      class="grid min-h-dvh place-items-center text-sm font-medium text-slate-600"
    >
      正在载入控制台…
    </div>
    <ToastContainer :login="isLoginPage" />
  </div>
</template>
