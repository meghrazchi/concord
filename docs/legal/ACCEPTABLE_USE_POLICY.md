# Acceptable Use Policy (Draft)

> Draft for legal review. Last updated: [date].

This policy applies to everyone who uses Concord to send, receive, or store email. It exists to protect recipients and to protect the sending reputation that all customers share. If you break it, we may pause your sending or suspend your account, as described in section 5.

## 1. You may only send mail people expect

- **Marketing and bulk mail** may be sent only to people who gave you their address and clearly agreed to receive that kind of mail from you. You must be able to show when and how each person agreed.
- **Transactional mail** must be triggered by the recipient's own action or account (a receipt, a password reset, a security alert). It must not carry marketing content.
- You must not send to lists that were purchased, rented, scraped, harvested, or obtained from a third party, whatever the seller claimed about consent.
- Lists of unknown or old origin must be confirmed by double opt-in before any other mail is sent to them.

## 2. Every marketing message must

- Identify you truthfully in the `From` name, address, and subject line.
- Include a working unsubscribe link and the one-click unsubscribe header. Concord adds the header; you must not remove or hide the link.
- Include your valid postal address.
- Stop within the time required by law after an unsubscribe. Concord enforces this immediately through the suppression list; you must not re-add an unsubscribed address without new consent.

## 3. Prohibited content and conduct

You must not use Concord to send, store, or link to:

- Phishing, fraud, or any message that impersonates another person or organization.
- Malware, or links to it.
- Content that is illegal where you or your recipients are, including content that infringes others' rights.
- Harassment, threats, or content that sexually exploits minors.
- High-risk bulk categories that reliably generate complaints, unless we have agreed in writing: payday loans, gambling, "get rich quick" offers, unlicensed pharmaceuticals, affiliate marketing to non-owned lists, and lead resale.

You must not:

- Send from a domain you do not control, or forge headers.
- Try to bypass sending limits, suppression, circuit breakers, or content checks, including by opening multiple accounts.
- Use transactional credentials or pools for marketing mail.
- Probe, scan, or attack the service or other customers; resell access without agreement; or use the service to test stolen credentials.
- Let an AI agent send mail without the limits and audit that Concord applies to agent tools.

## 4. Measured limits

We measure the results of your sending. These thresholds apply per sending domain:

| Measure | Limit | What happens above it |
| :--- | :--- | :--- |
| Hard bounces | 4% | The affected stream pauses automatically |
| Spam complaints | 0.08% | The affected stream pauses automatically |
| Spam-trap hits or blocklisting traced to your mail | Any | Review; possible suspension |
| Malware in an outbound message | Any | The message is blocked; the credential may be suspended |

New accounts start with lower volume limits and stricter content checks until they have a clean record.

## 5. What we do when the policy is broken

- **Automatic pause.** Sending for the affected stream stops immediately. You are told why, by email, webhook, and in the console.
- **Review.** Our abuse team looks at the evidence. They can see your message samples only through a recorded, time-limited access grant that appears in your audit log.
- **Outcome.** We resume sending, resume it with conditions (for example, a cleaned list and a temporary lower limit), or suspend the account. Phishing, malware, and deliberate spam lead to suspension without notice.
- **Evidence.** We keep records related to abuse cases for [24 months].

We may report illegal activity to the authorities and may share information needed to stop ongoing abuse with affected providers.

## 6. Reporting abuse

Send reports to `abuse@[domain]` with the full message headers. We acknowledge reports within one business day, and act on phishing and malware reports within one hour.

## 7. Changes

We may update this policy. We will tell account owners at least [30 days] before a change that restricts previously allowed use, except where a change is needed urgently to stop abuse or comply with law.
