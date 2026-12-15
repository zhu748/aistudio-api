const two = (value: number) => String(value).padStart(2, '0')

// 只有账号 created_at 和调度器 last_used 的这个格式约定为 UTC。
// 不修改用于分组、实例校验的原始字段，也不重解释带偏移或本地 ISO 时间。
const accountUTC = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/

export function formatAccountTime(
  value?: string | Date | null,
  opts: { withSeconds?: boolean } = {}
): string {
  if (!value) return '-'
  const utc = typeof value === 'string' && accountUTC.test(value)
  const stamp = utc ? value.replace(' ', 'T') + 'Z' : value
  const date = typeof stamp === 'string' ? new Date(stamp) : stamp
  if (Number.isNaN(date.getTime())) return typeof value === 'string' ? value : '-'
  // Date 会把 2 月 30 日、24:00 等进位到另一天。保留异常原文。
  if (utc && date.getUTCDate() !== Number(value.slice(8, 10))) return value

  const minute = `${two(date.getMonth() + 1)}/${two(date.getDate())} ${two(date.getHours())}:${two(date.getMinutes())}`
  return opts.withSeconds ? `${minute}:${two(date.getSeconds())}` : minute
}
