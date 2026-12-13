import { expect, test } from 'bun:test'
import { requestDeliveryPending, requestResultClass, requestResultLabel } from '../src/utils/requests.ts'

test.each([
  ['success', undefined, false, '成功', '成功', 'bg-emerald-50'],
  ['success', null, false, '成功', '成功', 'bg-emerald-50'],
  ['success', 'awaiting_delivery', true, '生成成功 · 等待交付', '生成成功 · 等待交付', 'bg-sky-50'],
  ['awaiting_delivery', undefined, true, '等待交付', '等待交付', 'bg-sky-50'],
  ['success', 'broken', false, '生成成功 · 交付中断', '生成成功 · 交付中断', 'bg-rose-50'],
  ['success', 'delivered', false, '成功', '成功 · 已交付', 'bg-emerald-50'],
  ['cancelled', 'expired', false, '已取消', '已取消 · 交付已过期', 'bg-slate-100'],
  ['error', 'awaiting_delivery', true, '失败 · 等待交付', '失败 · 等待交付', 'bg-rose-50'],
] as const)('request result %s with a %s receipt distinguishes generation from delivery',
  (result, delivery_state, pending, listLabel, detailLabel, statusColor) => {
    const outcome = { result, delivery_state }
    expect(requestResultLabel(outcome)).toBe(listLabel)
    expect(requestResultLabel(outcome, true)).toBe(detailLabel)
    expect(requestDeliveryPending(outcome)).toBe(pending)
    expect(requestResultClass(outcome)).toContain(statusColor)
  },
)
