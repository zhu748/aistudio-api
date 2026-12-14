<script setup lang="ts">
import Button from '@/components/ui/Button.vue'
import { useAccountsStore } from '@/stores/accounts.ts'
import type { AccountWithStats } from '@/types/accounts.ts'

// Only the buttons need the shared pending state, not every row and quota grid.
defineProps<{ account: AccountWithStats }>()
const accounts = useAccountsStore()
</script>

<template>
  <Button
    variant="secondary"
    size="xs"
    :loading="accounts.activatingId === account.id"
    :disabled="!!accounts.activatingId"
    @click="accounts.activateAccount(account)"
  >
    <span>激活</span>
  </Button>
</template>
