// Keep the process-local timezone scoped to the full (possibly asynchronous) test.
export async function inTimeZone(zone: string, check: () => void | Promise<void>) {
  const saved = process.env.TZ
  process.env.TZ = zone
  try {
    await check()
  } finally {
    if (saved === undefined) delete process.env.TZ
    else process.env.TZ = saved
  }
}
