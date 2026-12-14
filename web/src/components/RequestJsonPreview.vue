<script setup lang="ts">
// Each read replaces the preview. Keep formatting local to the mounted <pre>:
// unrelated modal updates skip it, and closed <details> stay searchable.
defineProps<{
  value: unknown
  indent?: 1 | 2
  missing?: string
}>()
</script>

<template>
  <pre>{{ value == null && missing ? missing : JSON.stringify(value, null, indent ?? 2) }}</pre>
</template>
