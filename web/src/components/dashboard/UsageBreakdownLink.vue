<script setup lang="ts">
import { computed } from 'vue'
import { stringifyQuery, useLink, useRouter } from 'vue-router'

const props = defineProps<{
  id: string
  by: 'accounts' | 'keys'
  name: string
  since: number
  until: number
}>()

const to = computed(() => ({
  path: '/requests',
  query: {
    since: String(props.since),
    until: String(props.until),
    ...(props.by === 'accounts'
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
    :title="name"
    :data-stats-link="by"
    class="inline-block max-w-full truncate align-top font-medium text-brand-700 hover:underline"
    @click="navigate"
  >
    {{ name }}
  </a>
</template>
