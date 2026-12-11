# Day-0 module (docs/runbooks/bootstrap.md step 5), the only one applied from
# a laptop: the versioned OpenTofu state bucket and the GitHub -> OpenBao
# trust that lets infra.yml and dns.yml read their credentials without any
# long-lived key in GitHub. Every later change runs in infra.yml.
#
# First run (the bucket does not exist yet): move backend.tf aside, apply
# with local state, put backend.tf back and run `tofu init -migrate-state`.
# Credentials: MINIO_USER/MINIO_PASSWORD (Object Storage keys of the
# project), VAULT_ADDR/VAULT_TOKEN (a short-lived OpenBao admin token).
terraform {
  required_version = ">= 1.11"
  required_providers {
    minio = { source = "aminueza/minio", version = "~> 3.48" }
    vault = { source = "hashicorp/vault", version = "~> 5.14" }
  }
}

variable "repository" {
  description = "GitHub repository (owner/name) whose workflows may read CI credentials."
  type        = string
}

variable "state_bucket" {
  description = "Name of the OpenTofu state bucket (must match the backends in envs/*)."
  type        = string
  default     = "concord-tofu-state"
}

variable "object_storage_endpoint" {
  description = "Hetzner Object Storage endpoint."
  type        = string
  default     = "fsn1.your-objectstorage.com"
}

provider "minio" {
  minio_server   = var.object_storage_endpoint
  minio_region   = "fsn1"
  minio_ssl      = true
  s3_compat_mode = true
}

provider "vault" {}

# Every state version is kept for a year: a broken apply can be rolled back
# to any earlier state.
module "state_bucket" {
  source          = "../modules/object-storage"
  name            = var.state_bucket
  noncurrent_days = 365
}

module "ci_trust" {
  source     = "../modules/ci-trust"
  repository = var.repository
}

# The Mail Core key encryption key: Transit mount, key, policy and Kubernetes
# auth role (docs/OPERATIONS.md "Key encryption keys"). Applied against the
# OpenBao that VAULT_ADDR names, so run it once per environment cluster.
module "core_keys" {
  source = "../modules/openbao-transit"
}
