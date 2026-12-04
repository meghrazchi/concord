# Sub-processors

> Template. Fill in real vendors when they are chosen; the list must be accurate before any customer data is processed. Last updated: [date].

Concord is self-managed ([ADR-028](../adr/ADR-028-self-managed-infrastructure.md)): databases, storage, queues, secrets, and monitoring run on servers we operate. The third parties below are the only ones that can process customer personal data. Customers are notified [30 days] before a sub-processor is added or replaced.

## Processing customer content or personal data

| Sub-processor | Purpose | Data involved | Location |
| :--- | :--- | :--- | :--- |
| Hetzner Online GmbH | Servers, private network, load balancers, and volumes for production | All customer data (encrypted at rest; provider has physical access) | Germany (Falkenstein, Nuremberg) and Finland (Helsinki) |
| [Second hosting provider] | Secondary MX, standby secret store, egress fallback | Queued inbound mail during an outage; outbound mail if egress fails over | [EU country] |
| [Off-site backup storage provider] | Encrypted, object-locked backups | Encrypted backups of all customer data | [Country] |
| [DNS and WAF provider] | Authoritative DNS; TLS termination and filtering for web endpoints | API and console traffic in transit (not mail transport, which connects directly) | [Global / region] |
| [Payment provider] | Billing | Account owner contact and payment details (never email content) | [Country] |

## Operational vendors (no customer content)

| Vendor | Purpose | Data involved |
| :--- | :--- | :--- |
| GitHub | Source code, CI/CD, container registry | No customer data; staff accounts |
| [Paging provider] | On-call alerts | Alert names and metadata; staff contact details |
| [Status page provider] | Public status | None |
| [Support desk provider], if used | Support tickets | Customer contact details and ticket text |

## Not sub-processors

- **Receiving mail providers** (for example Gmail or Outlook) receive mail because the customer addressed it to their users. They act independently.
- **Customer-connected DNS providers** act for the customer under the customer's own account.
- **Reputation and blocklist lookups** (DNSBLs, URL reputation) receive IP addresses, domains, or URL hashes, not message content or recipient addresses. [Confirm per vendor.]
- **AI model providers:** none. Customer content is not sent to third-party AI services.
