<script setup lang="ts">
import type { LogPage } from '@/api/operations.ts'

defineProps<{ page: LogPage }>()
</script>

<template>
  <p
    v-if="page.source === 'memory' || page.partial || (page.dropped ?? 0) > 0"
    role="status"
    class="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm leading-relaxed text-amber-900"
  >
    <template v-if="page.source === 'memory'">
      文件归档不可用，当前结果仅读取内存中的实时日志。清空实时日志或重启服务后，这些记录将无法再查到。
    </template>
    <template v-else>
      <template v-if="page.partial">
        有归档文件无法读取，结果可能不完整。请检查文件和读取权限后重新查询。
      </template>
      <template v-if="(page.dropped ?? 0) > 0">
        本次文件归档启动以来，共有 {{ page.dropped?.toLocaleString() }} 条日志写入失败。此数统计所有日志，不限当前筛选。
      </template>
    </template>
  </p>
  <p
    v-else-if="page.source === 'archive'"
    class="text-xs leading-relaxed text-slate-600"
  >
    当前结果来自文件归档。较早的日志可能已被轮转清理。
  </p>
</template>
