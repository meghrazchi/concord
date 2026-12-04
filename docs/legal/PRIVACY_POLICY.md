# Privacy Policy (Draft)

> Draft for legal review. Last updated: [date]. Controller: [legal entity, address]. Contact: `privacy@[domain]`. [Data protection officer / EU representative, if required.]

This policy explains how [Company] ("Concord", "we") handles personal data when you use our website, console, and services **as our customer or visitor**. It does not cover the email and contact data our customers process through Concord; for that data the customer is the controller and we act as their processor under the [Data Processing Agreement](./DATA_PROCESSING_AGREEMENT.md).

## 1. Data we collect and why

| Data | Purpose | Legal basis (GDPR) |
| :--- | :--- | :--- |
| Account data: name, work email, password hash or passkey public key, MFA settings | Create and secure your account | Contract |
| Organization and billing data: company name, address, tax ID, plan, invoices. **Card data is handled by our payment provider and never stored by us** | Billing and tax records | Contract; legal obligation |
| Security logs: sign-ins, IP address, user agent, actions in the console and API (audit log) | Protect accounts, investigate abuse, show you your audit history | Legitimate interests; contract |
| Usage data: message counts, delivery statistics, storage used | Enforce plan limits, invoice, plan capacity | Contract; legitimate interests |
| Support messages | Answer you | Contract |
| Signup verification data: domain age, payment verification result | Prevent abuse of the platform | Legitimate interests |

We do not use advertising trackers. The console and webmail set only the cookies needed to keep you signed in and protect against request forgery. [Confirm for the marketing website.]

We do not sell personal data. We do not use customer content to train AI models, and we do not send it to third-party AI services.

## 2. How long we keep it

| Data | Retention |
| :--- | :--- |
| Account data | While the account exists, then 30 days |
| Audit logs | 24 months |
| Billing records | [As required by tax law, typically 7–10 years] |
| Operational logs (with personal data redacted) | 30 days |
| Abuse case records | 24 months after the case closes |
| Backups | 35 days |

## 3. Who we share it with

- **Service providers** listed in [SUBPROCESSORS.md](./SUBPROCESSORS.md), under contracts that limit their use of the data.
- **Authorities**, when the law requires it. We review each request, disclose the minimum, and tell the affected customer unless the law forbids it.
- **A successor**, if the business is reorganized or sold, under this policy.

## 4. Where it is stored

Customer data, including backups, is stored in [region pair, for example two data centres in the EU]. [Describe any transfer outside that area and the safeguard used, such as Standard Contractual Clauses.]

## 5. How we protect it

Encryption in transit and at rest, tenant isolation enforced in the database, time-limited and audited staff access, signed software releases, tested backups, and independent penetration testing. See [SECURITY_AND_OBSERVABILITY.md](../../SECURITY_AND_OBSERVABILITY.md) for the engineering detail.

## 6. Your rights

Depending on where you live, you can ask to access, correct, delete, restrict, or export your personal data, and object to processing based on legitimate interests. Write to `privacy@[domain]`. We answer within one month. You can also complain to your data protection authority.

If you are a **recipient** of email sent by one of our customers, that customer decides why and how your data is used. Use the unsubscribe link in the message or contact the sender. If you write to us, we will pass your request to them and, for abuse, act under our [Acceptable Use Policy](./ACCEPTABLE_USE_POLICY.md).

## 7. Changes

We will post changes here and notify account owners of material changes at least [30 days] before they take effect.
