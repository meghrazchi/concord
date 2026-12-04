# Terms of Service (Draft Outline)

> Draft outline for counsel. The commercial and liability clauses must be written by a lawyer; this document fixes the **product-specific** points so the contract matches how the service behaves. Last updated: [date].

## 1. Parties and acceptance

[Company] provides the Concord email service to the organization that accepts these terms ("Customer"). The person accepting confirms they may bind the Customer.

## 2. The service

- Transactional and marketing email sending by API and SMTP; business mailboxes; DNS automation; access for AI agents through MCP and tool calling.
- Service levels, credits, and support are in the [SLA](../SLA.md). **Credits are the sole remedy for unavailability.**
- **No delivery guarantee.** Concord authenticates, queues, and attempts delivery of accepted mail. Whether a receiving provider accepts a message or places it in the inbox is outside Concord's control.
- Beta features are provided as is and may change or end.

## 3. Customer responsibilities

- Comply with the [Acceptable Use Policy](./ACCEPTABLE_USE_POLICY.md) and with the laws that apply to its mail (for example GDPR/ePrivacy, CAN-SPAM, CASL).
- Have a lawful basis, and consent where required, for every recipient.
- Keep credentials secret, use the access controls provided, and tell Concord promptly about suspected compromise.
- Control the domains it sends from and keep the required DNS records in place.
- Remain responsible for actions taken by its users, API keys, and **AI agents acting with its tokens**.

## 4. Automatic enforcement

The Customer agrees that Concord may, without prior notice, reject messages, pause a sending stream, lower limits, or suspend the account when automated controls or the abuse team detect a breach of the Acceptable Use Policy or a risk to shared sending reputation. Concord will state the reason and the steps to resume. Paused or rejected sending under this section is not downtime.

## 5. Fees and plans

[Pricing, billing cycle, taxes, late payment.] Usage is measured by Concord's metering records. On non-payment, the account moves to a restricted plan after [N] days' notice; data is not deleted outside the retention schedule.

## 6. Data

- Customer owns its content. Concord processes it only to provide the service, under the [Data Processing Agreement](./DATA_PROCESSING_AGREEMENT.md).
- Concord does not use customer content to train AI models or send it to third-party AI services.
- Retention and deletion follow the schedule in [COMPLIANCE.md §3](../COMPLIANCE.md#3-data-retention-schedule). After termination, data can be exported for 30 days and is then deleted; backups expire within a further 35 days.
- Concord may use aggregated, non-identifying statistics to operate and improve the service, including spam and abuse detection across customers.

## 7. Security

Concord maintains the measures described in the DPA annex. The Customer is told of a personal-data breach affecting its data without undue delay and within 48 hours of confirmation.

## 8. Third-party and open-source components

Concord's own source code is published under the MIT License. The hosted service is governed by these terms, not by that licence. The service also includes third-party open-source software under its own licences. [Link to the SBOM published with each release.]

## 9. Confidentiality · 10. Intellectual property · 11. Warranties and disclaimers · 12. Limitation of liability · 13. Indemnities

[Counsel to draft.] Points to reflect: the Customer indemnifies Concord for claims arising from the content of its mail and from sending without consent; liability caps should account for the shared-reputation harm that abusive sending causes.

## 14. Term and termination

Either party may terminate for convenience with [N] days' notice [or at the end of the billing period]. Concord may terminate immediately for serious or repeated breach of the Acceptable Use Policy. Dedicated IP addresses remain Concord's and are not transferred.

## 15. Changes · 16. Governing law and disputes · 17. General

[Counsel to draft.] Changes to these terms: [30 days'] notice to account owners.
