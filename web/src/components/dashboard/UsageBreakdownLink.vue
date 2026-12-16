<script setup lang="ts">
import { computed } from 'vue'
import type { LocationQueryRaw } from 'vue-router'
import { useUsageLinks } from './useUsageLinks.ts'

const props = defineProps<{ id: string; name: string; query: LocationQueryRaw }>()

// ModelStatsRow supplies the same filter object as its total. Its identity
// changes with the model or range, not when new account metrics arrive.
const links = useUsageLinks(() => 'accounts', () => props.query)
const href = computed(() => links.href(props.id))
</script>

<template>
  <a
    :href="href"
    :data-stats-link="`account:${id}`"
    class="text-brand-700 hover:underline"
    @click="links.open($event, id)"
  >
    {{ name }}
  </a>
</template>
