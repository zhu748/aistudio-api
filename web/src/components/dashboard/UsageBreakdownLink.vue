<script setup lang="ts">
import { computed } from 'vue'
import { stringifyQuery, useLink, useRouter, type LocationQueryRaw } from 'vue-router'

const props = defineProps<{
  id: string
  name: string
} & (
  | { by: 'accounts' | 'keys'; since: number; until: number; query?: never }
  | { by: 'model'; query: LocationQueryRaw; since?: never; until?: never }
)>()

// ModelStatsRow supplies the same filter object as its total. Its identity
// changes with the model or range, not when new account metrics arrive.
const to = computed(() => ({
  path: '/requests',
  query: {
    ...(props.by === 'model'
      ? props.query
      : { since: String(props.since), until: String(props.until) }),
    ...(props.by !== 'keys'
      ? { account_id: props.id === '未调度' ? '__unassigned__' : props.id }
      : { key_id: props.id === '匿名' ? '__anonymous__' : props.id }),
  },
}))

// The absolute target has a nonempty query, no params or hash. As in
// ModelStatsRow, keep router navigation and custom query serialization.
const { history, stringifyQuery: custom } = useRouter().options
const { href: resolved, navigate } = useLink({ to })
const href = custom ? resolved : computed(() =>
  history.createHref(to.value.path + '?' + stringifyQuery(to.value.query)),
)
</script>

<template>
  <a
    :href="href"
    :title="by === 'model' ? undefined : name"
    :data-stats-link="by === 'model' ? `account:${id}` : by"
    class="text-brand-700 hover:underline"
    :class="{ 'inline-block max-w-full truncate align-top font-medium': by !== 'model' }"
    @click="navigate"
  >
    {{ name }}
  </a>
</template>
