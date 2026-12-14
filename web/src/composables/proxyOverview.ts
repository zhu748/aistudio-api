import type { InjectionKey } from 'vue'

// Only primitive display facts in the signed-in layout. Never keep addresses,
// accounts, form drafts, or actionable rows after leaving the page.
type Overview = {
  session: number
  readAt: number
  configured: boolean
  bridge?: boolean
  accounts: number
  exits: number
}
export type ProxyOverviewSlot = { last?: Overview }
export const proxyOverviewKey: InjectionKey<ProxyOverviewSlot> = Symbol()
