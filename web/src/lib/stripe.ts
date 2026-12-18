/** Stripe hosts the payment pages; only an https URL on stripe.com is followed. */
export function stripeUrl(value: string): string | undefined {
  try {
    const url = new URL(value)
    if (
      url.protocol === 'https:' &&
      (url.hostname === 'stripe.com' || url.hostname.endsWith('.stripe.com'))
    )
      return url.toString()
  } catch {
    // not a URL
  }
  return undefined
}
