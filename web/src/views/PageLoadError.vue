<script setup lang="ts">
import Button from '@/components/ui/Button.vue'
import { usePageRefresh } from '@/composables/usePageRefresh.ts'

// Refreshing data cannot restore a missing page bundle. Keep reload explicit.
usePageRefresh(() => false)

function reload() {
  window.location.reload()
}
</script>

<template>
  <section
    role="alert"
    class="mx-auto max-w-md px-5 py-16 text-center"
  >
    <h1 class="text-lg font-semibold text-slate-950">
      未能载入此页面
    </h1>
    <p class="mt-2 mb-5 text-sm leading-relaxed text-slate-600">
      控制台版本可能已更新，或网络连接已中断。请确认连接后重新加载。
    </p>
    <Button
      variant="brand"
      @click="reload"
    >
      重新加载控制台
    </Button>
  </section>
</template>
