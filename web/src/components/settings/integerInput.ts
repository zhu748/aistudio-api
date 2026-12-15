// Check decimal digits before accepting a Number: both 1e-999 and
// 2.0000000000000001 round to integers, but neither is a whole number.
export function integerInput(raw: string, min: number, max: number): number | undefined {
  const match = /^-?(\d*)(?:\.(\d*))?(?:e([+-]?\d+))?$/i.exec(raw)
  if (!match) return
  const [, whole, fraction = '', exponent = '0'] = match
  const digits = whole + fraction
  const point = Math.max(0, whole.length + Number(exponent))
  if (!digits || /[1-9]/.test(digits.slice(point))) return
  const value = Number(raw)
  if (Number.isInteger(value) && value >= min && value <= max) return value
}
