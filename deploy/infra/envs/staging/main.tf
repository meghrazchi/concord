# staging environment of Concord on Hetzner Cloud (ADR-017, ADR-029).
# Applied only by .github/workflows/infra.yml (environment infra-staging); a
# laptop never holds these credentials. Credentials come from the
# environment: HCLOUD_TOKEN, MINIO_USER/MINIO_PASSWORD (Object Storage),
# AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY (state backend, the same keys) and
# SOPS_AGE_KEY (Talos secrets), all read from OpenBao through GitHub OIDC.
terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
    minio  = { source = "aminueza/minio", version = "~> 3.48" }
  }

  # State in the versioned bucket created by deploy/infra/bootstrap; S3
  # native locking (a lock object next to the state).
  backend "s3" {
    bucket                      = "concord-tofu-state"
    key                         = "staging/terraform.tfstate"
    region                      = "fsn1"
    endpoints                   = { s3 = "https://fsn1.your-objectstorage.com" }
    use_path_style              = true
    use_lockfile                = true
    skip_credentials_validation = true
    skip_region_validation      = true
    skip_requesting_account_id  = true
    skip_metadata_api_check     = true
    skip_s3_checksum            = true
  }
}

provider "hcloud" {}

provider "minio" {
  minio_server   = var.object_storage_endpoint
  minio_region   = var.object_storage_region
  minio_ssl      = true
  s3_compat_mode = true
}

module "network" {
  source = "../../modules/network"
  name   = var.cluster
}

module "firewall" {
  source      = "../../modules/firewall"
  cluster     = var.cluster
  admin_cidrs = var.admin_cidrs
}

module "cluster" {
  source                     = "../../modules/cluster"
  cluster                    = var.cluster
  network_id                 = module.network.network_id
  nodes_subnet               = module.network.nodes_subnet
  nodes                      = var.nodes
  talos_version              = var.talos_version
  talos_schematic            = var.talos_schematic
  kubernetes_version         = var.kubernetes_version
  talos_secrets_file         = "${path.module}/talos-secrets.sops.yaml"
  schedule_on_control_planes = var.schedule_on_control_planes
  node_patches               = module.mail.node_patches
}

# Egress Floating IPs and PTRs from the inventory that deploy/dns publishes
# (egress.auto.tfvars.json; scripts/check-egress-dns.sh compares the two).
module "mail" {
  source         = "../../modules/mail"
  zone           = var.zone
  mail_nodes     = module.cluster.mail_nodes
  inventory_file = "${path.module}/${var.egress_inventory_file}"
  reserved       = var.egress_reserved
  egress_node    = var.egress_node
}

module "load_balancers" {
  source     = "../../modules/load-balancers"
  cluster    = var.cluster
  network_id = module.network.network_id
  location   = var.load_balancer_location
  ptr        = { submission = "smtp.${var.zone}" }
}

# Off-site copies go to the second provider (ADR-025); this bucket holds the
# in-region blob backups of SeaweedFS.
module "blobs" {
  source           = "../../modules/object-storage"
  name             = "${var.cluster}-blobs"
  noncurrent_days  = 35
  object_lock_days = 30
}

# Stalwart's blob bucket is copied under the prefix stalwart-blobs/ of the
# bucket above (deploy/charts/stalwart blobBackup). Its PostgreSQL database
# has a bucket of its own: CloudNativePG's WAL archive and base backups
# (deploy/gitops/platform/stalwart-db.values.yaml). Versioned, with replaced
# and deleted versions kept 35 days, the erasure horizon of
# docs/COMPLIANCE.md; barman's retention policy (35d) deletes the rest.
module "stalwart_db_backups" {
  source          = "../../modules/object-storage"
  name            = "${var.cluster}-stalwart-db"
  noncurrent_days = 35
}
