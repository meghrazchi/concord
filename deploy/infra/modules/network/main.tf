# One private Network across the three eu-central locations (ADR-029). Cilium
# runs in tunnel mode over it with WireGuard, because Hetzner does not encrypt
# private Network traffic. Hetzner Cloud Firewalls do not filter it either:
# east-west policy is Cilium's.
terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
  }
}

variable "name" {
  description = "Network name, for example concord-prod."
  type        = string
}

variable "ip_range" {
  description = "Range of the private Network."
  type        = string
  default     = "10.0.0.0/16"
}

variable "nodes_subnet" {
  description = "Subnet of the servers and load balancers (inside ip_range)."
  type        = string
  default     = "10.0.1.0/24"
}

variable "network_zone" {
  description = "Hetzner network zone; its locations are the three topology zones."
  type        = string
  default     = "eu-central"
}

resource "hcloud_network" "this" {
  name              = var.name
  ip_range          = var.ip_range
  delete_protection = true
  labels            = { managed-by = "opentofu", cluster = var.name }
}

resource "hcloud_network_subnet" "nodes" {
  network_id   = hcloud_network.this.id
  type         = "cloud"
  network_zone = var.network_zone
  ip_range     = var.nodes_subnet
}

output "network_id" {
  description = "Network ID; read through the subnet so that servers attach after it exists."
  value       = hcloud_network_subnet.nodes.network_id
}

output "nodes_subnet" {
  description = "Subnet of the servers (Talos kubelet and etcd addresses)."
  value       = hcloud_network_subnet.nodes.ip_range
}
