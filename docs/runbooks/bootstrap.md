# Bootstrap — Day-0 Manual Steps

These steps are done once by a person ([PLAN.md §9](../../PLAN.md#9-day-0-steps-that-cannot-be-automated)). Record the owner and date in the table when a step is done. Everything after this page is code.

| # | Step | Owner | Done on | Evidence (link, no secrets) |
| :--- | :--- | :--- | :--- | :--- |
| 1 | Hetzner account opened, first invoice paid, data processing agreement signed, account limits raised | | | |
| 1a | Outbound port 25 unblock requested for the account (possible one month after opening) and granted | | | |
| 1b | Second-provider account opened; port 25 and PTR control confirmed there | | | |
| 2 | Floating IPv4s allocated for each pool; each one checked on Spamhaus, Talos, SenderScore, and with a test send to Outlook.com before acceptance | | | |
| 3 | Platform domains registered; registrar lock on; DNSSEC signing switched on at the DNS provider and the DS record published at the registrar | | | |
| 4 | GitHub organization created; 2FA enforced; repository settings applied ([GIT_FLOW.md §7](../GIT_FLOW.md#7-repository-settings-to-apply-once)) | | | |
| 5 | Hosting accounts and the seal OpenBao created; the OpenTofu state bucket and the GitHub OIDC trust created by `deploy/infra/bootstrap`; Talos snapshot uploaded | | | |
| 6 | age keys generated and listed in `.sops.yaml`; Talos secrets bundle encrypted per environment; OpenBao recovery shares distributed to 5 holders (3 needed) | | | |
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

`deploy/infra/bootstrap` is the only module applied from a laptop. It creates the versioned state bucket and the GitHub OIDC trust in OpenBao (one JWT role per GitHub environment: `infra-plan`, `infra-staging`, `infra-prod`, `dns-plan`, `dns-prod`). The seal OpenBao node is not in code yet: create it by hand and record it here.

1. Re-check Hetzner's current server types, limits and Object Storage endpoints; adjust `envs/*/terraform.tfvars` and the backends in a pull request.
2. Create Object Storage keys for the project and a short-lived OpenBao admin token. Export `MINIO_USER`, `MINIO_PASSWORD`, `VAULT_ADDR`, `VAULT_TOKEN`.
3. The bucket does not exist yet, so the first apply uses local state: `mv backend.tf backend.tf.off && tofu init && tofu apply`, then `mv backend.tf.off backend.tf && tofu init -migrate-state`, and delete the local state file.
4. Store each environment's CI credentials in OpenBao at `kv/ci/<environment>`: `hcloud_token` (read-only for `infra-plan`, as `hcloud_token_staging` and `hcloud_token_prod`), `s3_access_key`, `s3_secret_key`, `sops_age_key` (`sops_age_key_<env>` for `infra-plan`) and `cloudflare_api_token` (read for `dns-plan`, edit for `dns-prod`).
5. Create the GitHub environments (`infra-prod` and `dns-prod` with required reviewers) and the repository variables `OPENBAO_ADDR`, `INFRA_RUNNER` (a runner inside `admin_cidrs`), `DNS_PLATFORM_JSON`, then `INFRA_ENABLED=true` and `DNS_ENABLED=true`.
6. Upload the Talos image: build the schematic in the Talos Image Factory (Hetzner platform), upload it as a snapshot (for example with `hcloud-upload-image`) with the labels `os=talos`, `talos-version=<version>` and `talos-schematic=<id>`, and put the schematic ID in `envs/*/terraform.tfvars`.

Delete the local credentials afterwards; every later apply runs in `infra.yml`.

### First environment rollout

1. Pull request with `admin_cidrs`, the schematic and the encrypted Talos secrets (step 6). Merge: `infra.yml` applies staging, then prod after approval. Talos bootstraps etcd on the first control plane.
2. Copy `tofu output dns_addresses` of each environment into `DNS_PLATFORM_JSON` (shape of `deploy/dns/platform.json`), with the platform domain's DKIM keys from its DNS plan.
3. New egress addresses go through `egress_reserved` and step 2 before they enter the inventory ([ip-warmup.md](./ip-warmup.md)).
4. Merge the DNS change: `dns.yml` refuses placeholder values, pushes after the `dns-prod` approval and runs `concordctl deliverability audit-dns`.

### 6. Key ceremony

- Generate one age key per operator and one CI key per environment (`age-keygen`). Put the public keys into `.sops.yaml` (the committed placeholders cannot encrypt anything) and the CI private keys into OpenBao (`kv/ci/infra-<env>`).
- Per environment: `talosctl gen secrets -o secrets.yaml`, then `sops -e secrets.yaml > deploy/infra/envs/<env>/talos-secrets.sops.yaml` and shred the plaintext. The pre-commit hook refuses a plaintext bundle.

- Two people present. Generate on an offline machine.
- Each recovery share goes to one holder, who stores it in a personal hardware-backed vault. No share is stored in any Concord system.
- Record who holds a share (not the share) in the table above. Repeat the ceremony when a holder leaves.

### 8. Feedback-loop registrations

Register with the platform domain and every egress IP range. The reporting addresses are `fbl@<platform domain>` (ARF) and the Postmaster API service account stored in OpenBao. Approval can take weeks; start as soon as the IPs have PTR records.
