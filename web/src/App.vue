<script setup lang="ts">
import { computed } from 'vue'
import { useRoute } from 'vue-router'
import AppLayout from '@/components/layout/AppLayout.vue'
import ConfirmDialog from '@/components/ui/ConfirmDialog.vue'
import { useAuthStore } from '@/stores/auth.ts'

const route = useRoute()
const authStore = useAuthStore()
// 初始导航完成前 matched 为空；退出/失效后也不再挂载管理布局和轮询。
const isLoginPage = computed(() => route.meta.public === true)
</script>

<template>
  <div class="min-h-screen bg-slate-50 text-slate-900">
    <ConfirmDialog />
    <router-view v-if="isLoginPage" />
    <AppLayout v-else-if="route.matched.length && authStore.canAccess">
      <router-view />
    </AppLayout>
  </div>
</template>
