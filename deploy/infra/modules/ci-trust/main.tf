# GitHub Actions -> OpenBao trust (no long-lived keys in GitHub, DEPLOYMENT.md
# section 8). A workflow job presents its OIDC token to OpenBao's JWT auth;
# a role bound to this repository and one GitHub environment returns a
# 15-minute token that may only read that environment's CI secrets
# (kv/ci/<environment>: Hetzner API token, Object Storage keys, the age key
# for SOPS, DNS provider token). Hetzner has no workload identity of its own,
# so those values live in OpenBao and are rotated there.
terraform {
  required_version = ">= 1.11"
  required_providers {
    vault = { source = "hashicorp/vault", version = "~> 5.14" }
  }
}

variable "repository" {
  description = "GitHub repository (owner/name) whose workflows may log in."
  type        = string
}

variable "environments" {
  description = "GitHub environments that get a role, each reading kv/ci/<environment>."
  type        = list(string)
  default     = ["infra-plan", "infra-staging", "infra-prod", "dns-plan", "dns-prod"]
}

variable "audience" {
  description = "Audience the workflows request for their OIDC token."
  type        = string
  default     = "openbao"
}

resource "vault_jwt_auth_backend" "github" {
  path               = "github-actions"
  description        = "GitHub Actions OIDC"
  oidc_discovery_url = "https://token.actions.githubusercontent.com"
  bound_issuer       = "https://token.actions.githubusercontent.com"
}

resource "vault_policy" "ci" {
  for_each = toset(var.environments)
  name     = "ci-${each.key}"
  policy   = <<-HCL
    path "kv/data/ci/${each.key}" {
      capabilities = ["read"]
    }
  HCL
}

resource "vault_jwt_auth_backend_role" "ci" {
  for_each        = toset(var.environments)
  backend         = vault_jwt_auth_backend.github.path
  role_name       = each.key
  role_type       = "jwt"
  bound_audiences = [var.audience]
  # Only jobs of this repository that run in this GitHub environment (which
  # carries the approval rules) can log in.
  bound_subject  = "repo:${var.repository}:environment:${each.key}"
  user_claim     = "job_workflow_ref"
  token_policies = [vault_policy.ci[each.key].name]
  token_ttl      = 900
  token_max_ttl  = 900
  token_type     = "batch"
}
