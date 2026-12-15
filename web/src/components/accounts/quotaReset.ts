const HOUR = 3_600_000
let pacificClock: Intl.DateTimeFormat | undefined

function pacificHour(time: number) {
  pacificClock ??= new Intl.DateTimeFormat('en-US', {
    timeZone: 'America/Los_Angeles', hour: '2-digit', hourCycle: 'h23',
  })
  return Number(pacificClock.format(time)) % 24
}

// 到美西下一次午夜还剩多少完整分钟，不是某个模型的冷却时间。
export function quotaResetCountdown(now: number): string {
  try {
    // 美西的整点也是 UTC 整点。先按当前偏移估算，再用目标时刻的钟面校正：
    // 跨过春季跳时会落在次日 01:00，跨过秋季回拨则落在当日 23:00。
    let midnight = (Math.floor(now / HOUR) + 24 - pacificHour(now)) * HOUR
    const hour = pacificHour(midnight)
    if (hour === 1) midnight -= HOUR
    else if (hour === 23) midnight += HOUR
    else if (hour !== 0) return '—'

    const minutes = Math.floor((midnight - now) / 60_000)
    return `${Math.floor(minutes / 60)}h ${minutes % 60}m`
  } catch {
    // 没有美西时区数据时，固定按 UTC−8 会在夏令时误报。
    return '—'
  }
}
