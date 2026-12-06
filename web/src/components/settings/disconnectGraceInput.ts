/** Validate the text before converting it: empty/exponent/rounded fractional input is not a duration. */
export function disconnectGraceInput(raw: string): number | null {
  if (!raw || /[^0-9]/.test(raw)) return null
  const seconds = Number(raw)
  return seconds <= 120 ? seconds : null
}
