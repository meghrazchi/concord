# Data Processing Agreement (Draft)

> Draft for legal review. It follows the structure of GDPR Article 28. The annexes are written from the system as designed and must be kept in step with it. Last updated: [date].

This agreement is part of the Terms of Service between [Company] ("Processor") and the Customer ("Controller").

## 1. Subject, duration, nature, and purpose

The Processor processes personal data on the Controller's behalf to provide email sending, receiving, storage, and related services, for the term of the Terms of Service plus the deletion period in section 9.

## 2. Types of data and data subjects

- **Data subjects:** the Controller's email recipients and contacts, people who write to the Controller's mailboxes, and the Controller's mailbox users.
- **Data:** email addresses, names, message headers and content, attachments, contact attributes supplied by the Controller, consent records, delivery and engagement events, IP addresses and user agents from opens and clicks where tracking is enabled.
- **Special categories:** not intended. The Controller decides what it sends and should enable short body retention for sensitive transactional mail.

## 3. Instructions

The Processor processes personal data only on the Controller's documented instructions, which are the Terms, this agreement, and the Controller's use of the service's features and APIs. The Processor tells the Controller if it believes an instruction breaks the law.

The Processor also processes limited data as an independent controller for security, abuse prevention, billing, and legal compliance, as described in the [Privacy Policy](./PRIVACY_POLICY.md). This includes keeping suppression entries and abuse evidence.

## 4. Confidentiality

Staff with access to personal data are bound by confidentiality. Access to Controller data requires a recorded, time-limited grant that is visible in the Controller's audit log.

## 5. Security

The Processor maintains the measures in Annex B and may improve them without reducing the overall level of protection.

## 6. Sub-processors

The Controller gives general authorization for the sub-processors in [SUBPROCESSORS.md](./SUBPROCESSORS.md). The Processor gives [30 days'] notice of additions or replacements; the Controller may object on reasonable data-protection grounds and, if no solution is found, terminate the affected service. The Processor imposes equivalent obligations on sub-processors and remains responsible for them.

## 7. Data subject requests and assistance

The service provides erasure, export, and suppression tools the Controller can use directly. The Processor forwards requests it receives to the Controller and gives reasonable help with impact assessments and regulator consultations.

## 8. Personal data breaches

The Processor notifies the Controller without undue delay and within 48 hours of confirming a breach affecting the Controller's data, with the nature of the breach, the data and people affected as far as known, the likely consequences, and the measures taken.

## 9. Deletion and return

On termination, the Controller can export its data for 30 days. The Processor then deletes it from production systems; backups expire within a further 35 days. Audit logs and abuse records are kept as stated in the retention schedule where the law permits.

## 10. Audits

The Processor provides its current security documentation, penetration test summary, and [SOC 2 report, when available]. Where these do not suffice, the Controller may audit once a year on [30 days'] notice, during business hours, under confidentiality, and without access to other customers' data.

## 11. International transfers

Data is stored in [region pair]. [Where a transfer outside the EEA/UK occurs, the Standard Contractual Clauses (module [2/3]) apply and are incorporated by reference.]

## Annex A — Processing details

As sections 1 and 2. Frequency: continuous. Retention: per [COMPLIANCE.md §3](../COMPLIANCE.md#3-data-retention-schedule), configurable by the Controller within the stated bounds.

## Annex B — Technical and organizational measures

| Area | Measure |
| :--- | :--- |
| Tenant isolation | Database row-level security forced on all tenant tables; tenant context set per transaction; search and object storage scoped per organization; automated cross-tenant tests on every release |
| Encryption in transit | TLS 1.2+ on all client endpoints; mutual TLS between internal services; encrypted node-to-node traffic; MTA-STS and DANE for mail transport where the peer supports them |
| Encryption at rest | Disk encryption on all nodes; envelope encryption (AES-256-GCM, per-record keys) for signing keys and secrets; keys held in a self-managed secret manager with split unseal shares |
| Access control | Single sign-on with phishing-resistant MFA for staff; no standing production access; time-limited, reason-bound, audited grants for customer data; emergency access requires two approvers and alerts the team |
| Authentication for customers | Hashed credentials (Argon2id), passkeys and TOTP, scoped API keys with instant revocation, OAuth 2.1 for AI agents |
| Application security | Code review on every change, static analysis, dependency and vulnerability scanning, fuzzing of protocol parsers, annual external penetration test |
| Supply chain | Signed, reproducible container images with SBOM and provenance; admission control rejects unsigned images |
| Malware and abuse | Antivirus scanning of all attachments in both directions; outbound policy checks; automatic circuit breakers |
| Logging | Append-only audit log kept 24 months; operational logs redact message content and full addresses |
| Resilience | Three-zone deployment; off-site encrypted backups with object lock; scheduled restore tests; documented RPO of 15 minutes and RTO of 4 hours for a regional disaster |
| Incident response | 24×7 on-call, documented runbooks, breach notification process |
| Data minimization and deletion | Configurable body retention; erasure and export APIs; automatic expiry by retention schedule |
| Personnel | Confidentiality obligations, security training, access removed on departure, quarterly access review |
