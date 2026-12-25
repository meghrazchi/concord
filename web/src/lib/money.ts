// Amounts are integers in the smallest unit of the currency (cents).

export function formatMoney(minorUnits: number, currency: string): string {
  return new Intl.NumberFormat(undefined, {
    style: 'currency',
    currency: currency.toUpperCase() || 'USD',
  }).format(minorUnits / 100)
}

/** "12.50" as 1250, rounding what a float cannot hold exactly. */
export function toMinorUnits(amount: string): number {
  return Math.round(Number(amount) * 100)
}
