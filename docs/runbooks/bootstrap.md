# Bootstrap — Day-0 Manual Steps

These steps are done once by a person ([PLAN.md §9](../../PLAN.md#9-day-0-steps-that-cannot-be-automated)). Record the owner and date in the table when a step is done. Everything after this page is code.

| # | Step | Owner | Done on | Evidence (link, no secrets) |
| :--- | :--- | :--- | :--- | :--- |
| 1 | Hetzner account opened, first invoice paid, data processing agreement signed, account limits raised | | | |
| 1a | Outbound port 25 unblock requested for the account (possible one month after opening) and granted | | | |
| 1b | Second-provider account opened; port 25 and PTR control confirmed there | | | |
| 2 | Floating IPv4s allocated for each pool; each one checked on Spamhaus, Talos, SenderScore, and with a test send to Outlook.com before acceptance | | | |
| 3 | Platform domains registered; registrar lock on; DNSSEC DS record published | | | |
| 4 | GitHub organization created; 2FA enforced; `deploy/infra/github` applied | | | |
| 5 | Hosting accounts, the seal OpenBao, and the OpenTofu state bucket created by `deploy/infra/bootstrap` | | | |
| 6 | age keys generated; OpenBao recovery shares distributed to 5 holders (3 needed) | | | |
| 7 | Seed mailboxes created at Gmail, Outlook.com, Yahoo, iCloud, GMX; app passwords stored in OpenBao | | | |
| 8 | Google Postmaster Tools, Microsoft SNDS + JMRP, Yahoo CFL registered | | | |
| 9 | Paging, status page, and heartbeat vendor accounts created | | | |
| 10 | Legal documents reviewed by counsel; billing provider account opened | | | |
| 11 | Penetration test vendor contracted | | | |

## Step notes

### 1a. Port 25 unblock request

Hetzner Cloud blocks outbound ports 25 and 465 for every new account. Submit the limit request from the Hetzner console once the account is a month old and the first invoice is paid. Say plainly what Concord is: a business email platform with authenticated sending only, verified customer domains, automatic bounce and complaint limits, and a staffed `abuse@` address. Until it is granted, only the Mailpit sink works; real outbound delivery does not. Re-check the current rules in Hetzner's cloud FAQ before applying, because they change.

### 2. Checking an address before accepting it

1. Query each address against Spamhaus ZEN, Barracuda, and SpamCop (`concordctl deliverability dnsbl --cidr <block>`).
2. Send a test message from the address to the Outlook.com seed mailbox. A `550 5.7.1 … blocked using Spamhaus` or `S3140`/`S3150` rejection means Microsoft blocks the address already.
3. Release the Floating IP and allocate another if it is listed on a major list or blocked at Microsoft. A listing on UCEPROTECT Level 3 alone is not a reason to reject it, because that list covers the whole provider network.
4. Ask the provider to set the RDAP abuse contact to `abuse@<platform domain>`.

### 5. First OpenTofu run

`deploy/infra/bootstrap` is the only module applied from a laptop. It creates the state bucket, the seal OpenBao node, and the GitHub OIDC trust. After it succeeds, delete the local credentials; every later apply runs in `infra.yml`.

### 6. Key ceremony

- Two people present. Generate on an offline machine.
- Each recovery share goes to one holder, who stores it in a personal hardware-backed vault. No share is stored in any Concord system.
- Record who holds a share (not the share) in the table above. Repeat the ceremony when a holder leaves.

### 8. Feedback-loop registrations

Register with the platform domain and every egress IP range. The reporting addresses are `fbl@<platform domain>` (ARF) and the Postmaster API service account stored in OpenBao. Approval can take weeks; start as soon as the IPs have PTR records.
