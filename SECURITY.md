# Security Policy

## Reporting a vulnerability

Please report security issues privately. Do not open a public issue.

- Email: `security@concord.example` (replace with the real address before publishing)
- Or use GitHub's **Report a vulnerability** button on the repository's Security tab.

Include the affected component, steps to reproduce, and the impact you observed. Please do not access data that is not yours, send mail to third parties, or degrade the service while testing.

## What to expect

| Step | Target |
| :--- | :--- |
| Acknowledgement | 2 business days |
| Initial assessment and severity | 5 business days |
| Fix for critical / high severity | 7 / 30 days |
| Coordinated public disclosure | Within 90 days, or earlier by agreement |

## Supported versions

Security fixes are released for the latest minor version. Release artifacts are signed with cosign and carry SBOM and SLSA provenance attestations; verify them with `make verify-images`.

## Scope

In scope: all code in this repository, the hosted API, SMTP submission, MCP endpoint, console, and webmail. Out of scope: denial-of-service testing, social engineering, and findings that require a compromised customer account or device.

The security design is documented in [SECURITY_AND_OBSERVABILITY.md](./SECURITY_AND_OBSERVABILITY.md) and [docs/COMPLIANCE.md](./docs/COMPLIANCE.md).
