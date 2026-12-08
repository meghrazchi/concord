# Public load balancers (ADR-029, DEPLOYMENT.md section 7): HTTPS ingress
# (443) and SMTP submission (465, 587), TCP with PROXY protocol so that the
# ingress and concord-smtp see client addresses (CONCORD_TRUSTED_PROXIES).
# They are created here rather than by the cloud controller so that their
# addresses, which deploy/dns publishes, survive a cluster rebuild. Targets
# are the nodes labelled ingress=true, over the private Network, on the fixed
# NodePorts of the ingress controller and concord-smtp Services (deploy/gitops).
terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
  }
}

variable "cluster" {
  description = "Cluster name; targets are servers labelled cluster=<name>,ingress=true."
  type        = string
}

variable "network_id" {
  description = "Private Network of the targets."
  type        = string
}

variable "location" {
  description = "Location of the load balancers."
  type        = string
}

variable "load_balancer_type" {
  description = "Hetzner load balancer type."
  type        = string
  default     = "lb11"
}

variable "ports" {
  description = "Listen port => NodePort, per load balancer."
  type        = map(map(number))
  default = {
    ingress    = { "443" = 30443 }
    submission = { "465" = 30465, "587" = 30587 }
  }
}

variable "ptr" {
  description = "Optional reverse DNS name of a load balancer's IPv4 (submission: smtp.<zone>)."
  type        = map(string)
  default     = {}
}

locals {
  services = merge([
    for lb, ports in var.ports : { for listen, node in ports : "${lb}-${listen}" => { lb = lb, listen = tonumber(listen), node = node } }
  ]...)
}

resource "hcloud_load_balancer" "this" {
  for_each           = var.ports
  name               = "${var.cluster}-${each.key}"
  load_balancer_type = var.load_balancer_type
  location           = var.location
  delete_protection  = true
  labels             = { managed-by = "opentofu", cluster = var.cluster }
}

resource "hcloud_load_balancer_network" "this" {
  for_each         = var.ports
  load_balancer_id = hcloud_load_balancer.this[each.key].id
  network_id       = var.network_id
}

resource "hcloud_load_balancer_target" "this" {
  for_each         = var.ports
  type             = "label_selector"
  load_balancer_id = hcloud_load_balancer.this[each.key].id
  label_selector   = "cluster=${var.cluster},ingress=true"
  use_private_ip   = true
  depends_on       = [hcloud_load_balancer_network.this]
}

resource "hcloud_load_balancer_service" "this" {
  for_each         = local.services
  load_balancer_id = hcloud_load_balancer.this[each.value.lb].id
  protocol         = "tcp"
  listen_port      = each.value.listen
  destination_port = each.value.node
  proxyprotocol    = true
  health_check {
    protocol = "tcp"
    port     = each.value.node
    interval = 10
    timeout  = 5
    retries  = 3
  }
}

resource "hcloud_rdns" "this" {
  for_each         = var.ptr
  load_balancer_id = hcloud_load_balancer.this[each.key].id
  ip_address       = hcloud_load_balancer.this[each.key].ipv4
  dns_ptr          = each.value
}

output "addresses" {
  description = "Public addresses by load balancer (deploy/dns platform.json ingress and submission)."
  value       = { for k, lb in hcloud_load_balancer.this : k => { ipv4 = lb.ipv4, ipv6 = lb.ipv6 } }
}
