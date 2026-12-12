# The key encryption key of the Mail Core (ADR-011, ADR-022, docs/OPERATIONS.md
# "Key encryption keys"): a Transit mount with one AES-256-GCM key that wraps
# the core's data keys, a policy that lets the core wrap and unwrap with it
# and nothing else, and the Kubernetes auth role that grants the policy to
# the concord-core service account. The core's transit driver
# (CONCORD_KEYS_DRIVER=transit) logs in as that role, so no OpenBao token is
# ever stored in a Secret.
#
# The Kubernetes auth method itself (mount "kubernetes", used by External
# Secrets as well) is part of the OpenBao platform install and is not
# created here.
terraform {
  required_version = ">= 1.11"
  required_providers {
    vault = { source = "hashicorp/vault", version = "~> 5.14" }
  }
}

variable "mount" {
  description = "Path of the Transit secrets engine (CONCORD_KEYS_TRANSIT_MOUNT)."
  type        = string
  default     = "transit"
}

variable "key_name" {
  description = "Name of the key that wraps data keys (CONCORD_KEYS_TRANSIT_KEY_NAME)."
  type        = string
  default     = "concord-kek"
}

variable "auth_mount" {
  description = "Path of the Kubernetes auth method (CONCORD_KEYS_TRANSIT_AUTH_MOUNT)."
  type        = string
  default     = "kubernetes"
}

variable "auth_role" {
  description = "Kubernetes auth role of the core (CONCORD_KEYS_TRANSIT_AUTH_ROLE)."
  type        = string
  default     = "concord-core"
}

variable "service_account" {
  description = "Service account of the Mail Core pods."
  type        = string
  default     = "concord-core"
}

variable "namespace" {
  description = "Namespace of the Mail Core pods."
  type        = string
  default     = "concord"
}

variable "audience" {
  description = "Audience of the projected service account token the core presents (the chart's openbao-token volume)."
  type        = string
  default     = "openbao"
}

variable "auto_rotate_days" {
  description = "Days between automatic key rotations. Old versions stay available to decrypt, so ciphertexts never need a rewrite."
  type        = number
  default     = 90

  validation {
    condition     = var.auto_rotate_days >= 1
    error_message = "auto_rotate_days must be at least 1."
  }
}

resource "vault_mount" "transit" {
  path        = var.mount
  type        = "transit"
  description = "Key encryption keys of the Mail Core"
}

resource "vault_transit_secret_backend_key" "kek" {
  backend = vault_mount.transit.path
  name    = var.key_name
  type    = "aes256-gcm96"
  # Never exportable, never deletable: losing the key makes every wrapped
  # data key (and so every encrypted secret and message body) unreadable.
  exportable         = false
  deletion_allowed   = false
  auto_rotate_period = var.auto_rotate_days * 86400
}

# Wrap and unwrap with this one key. No rewrap, rotate, key read or export:
# the core never needs them, and a stolen core token cannot change the key.
resource "vault_policy" "core_keys" {
  name   = "concord-core-keys"
  policy = <<-HCL
    path "${vault_mount.transit.path}/encrypt/${vault_transit_secret_backend_key.kek.name}" {
      capabilities = ["update"]
    }
    path "${vault_mount.transit.path}/decrypt/${vault_transit_secret_backend_key.kek.name}" {
      capabilities = ["update"]
    }
  HCL
}

resource "vault_kubernetes_auth_backend_role" "core" {
  backend                          = var.auth_mount
  role_name                        = var.auth_role
  bound_service_account_names      = [var.service_account]
  bound_service_account_namespaces = [var.namespace]
  audience                         = var.audience
  token_policies                   = [vault_policy.core_keys.name]
  token_ttl                        = 3600
  token_max_ttl                    = 86400
}

output "policy_name" {
  description = "Policy granted to the core's Kubernetes auth role."
  value       = vault_policy.core_keys.name
}
