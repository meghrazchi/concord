# Legal & Policy Drafts

> **These are engineering drafts, not legal advice.** They describe what the product actually does so that counsel has an accurate starting point. Nothing here may be published until a qualified lawyer has reviewed it for the jurisdictions you operate in. Text in `[brackets]` is a placeholder.

| Document | Purpose | Review needed |
| :--- | :--- | :--- |
| [ACCEPTABLE_USE_POLICY.md](./ACCEPTABLE_USE_POLICY.md) | What customers may and may not send | Counsel + abuse desk lead |
| [PRIVACY_POLICY.md](./PRIVACY_POLICY.md) | How Concord handles personal data as a controller | Counsel |
| [TERMS_OF_SERVICE.md](./TERMS_OF_SERVICE.md) | Contract outline with the product-specific clauses filled in | Counsel |
| [DATA_PROCESSING_AGREEMENT.md](./DATA_PROCESSING_AGREEMENT.md) | Processor terms, including the technical and organizational measures | Counsel |
| [SUBPROCESSORS.md](./SUBPROCESSORS.md) | Third parties that process customer data | Kept current by engineering; the CI check against `deploy/infra` is planned (ADR-028) |

The technical facts these drafts rely on are maintained in [COMPLIANCE.md](../COMPLIANCE.md), [SLA.md](../SLA.md), and [SECURITY_AND_OBSERVABILITY.md](../../SECURITY_AND_OBSERVABILITY.md). When one of those changes, update the draft in the same pull request.
