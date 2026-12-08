# Egress addresses and reverse DNS of the mail nodes (ADR-029, DEPLOYMENT.md
# section 7). One Floating IPv4 per egress hostname, named by the egress
# inventory (deploy/kumomta/egress-inventory.json in prod): its PTR is the
# hostname, which is also KumoMTA's EHLO name and the A record deploy/dns
# publishes (scripts/check-egress-dns.sh keeps the three equal).
#
# Floating IPs outlive servers: replacing a mail node keeps every address and
# its reputation. Each is assigned to one mail node and configured on its
# public interface by a Talos config patch (output node_patches), so that
# KumoMTA (hostNetwork) can bind it as a source address.
#
# A new address is allocated before it enters the inventory: put the
# hostname in egress_reserved, apply, check the address (bootstrap step 2),
# then move it into the inventory with that address. An inventory address that
# differs from the allocated one fails the plan.

terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
  }
}

variable "zone" {
  description = "Platform zone; a mail node's own address gets the PTR <node>.<zone> (mx1.concord.example)."
  type        = string
}

variable "mail_nodes" {
  description = "Mail nodes by short name (cluster module output mail_nodes)."
  type = map(object({
    id       = string
    location = string
    ipv4     = string
    ipv6     = optional(string)
  }))

  validation {
    condition     = length(var.mail_nodes) > 0
    error_message = "At least one mail node is needed to hold the egress addresses."
  }
}

variable "inventory_file" {
  description = "Egress inventory JSON (deploy/kumomta/egress-inventory.json shape). Every entry is allocated; a retired IP keeps its address and PTR until it is removed from the file."
  type        = string
}

variable "reserved" {
  description = "Hostnames to allocate before they enter the inventory (no address expected yet)."
  type        = list(string)
  default     = []
}

variable "verify_addresses" {
  description = "Fail when an inventory address differs from the allocated Floating IP. Only tests with a mocked provider (one fake address for every IP) turn it off."
  type        = bool
  default     = true
}

variable "egress_node" {
  description = "Optional pinning of an egress hostname to a mail node; the others are spread over the nodes in name order."
  type        = map(string)
  default     = {}
}

locals {
  ips      = jsondecode(file(var.inventory_file)).ips
  listed   = [for e in local.ips : lower(trimsuffix(e.hostname, "."))]
  reserved = [for h in var.reserved : lower(trimsuffix(h, "."))]
  # Hostname => { pool, address } (address null while reserved).
  egress = merge(
    { for h in local.reserved : h => { pool = "reserved", address = null } },
    { for i, e in local.ips : local.listed[i] => { pool = e.pool, address = e.ip } },
  )
}

check "inventory_is_consistent" {
  assert {
    condition     = length(distinct(local.listed)) == length(local.listed)
    error_message = "A hostname is listed twice in ${var.inventory_file}."
  }
  assert {
    condition     = length(setintersection(toset(local.listed), toset(local.reserved))) == 0
    error_message = "A reserved hostname is already in ${var.inventory_file}; remove it from reserved."
  }
  assert {
    condition     = alltrue([for h in keys(local.egress) : can(regex("^([a-z0-9]([a-z0-9-]*[a-z0-9])?\\.)+[a-z]{2,}$", h))])
    error_message = "Egress hostnames must be fully qualified domain names."
  }
}

locals {
  nodes   = sort(keys(var.mail_nodes))
  hosts   = sort(keys(local.egress))
  node_of = { for i, h in local.hosts : h => lookup(var.egress_node, h, local.nodes[i % length(local.nodes)]) }
}

resource "hcloud_floating_ip" "egress" {
  for_each          = local.egress
  type              = "ipv4"
  name              = each.key
  description       = "egress ${each.value.pool}: ${each.key}"
  home_location     = var.mail_nodes[local.node_of[each.key]].location
  delete_protection = true
  labels            = { managed-by = "opentofu", role = "egress", pool = each.value.pool }

  lifecycle {
    # A new home location would mean a new address: never replace one for that.
    ignore_changes = [home_location]
    postcondition {
      condition     = !var.verify_addresses || each.value.address == null || self.ip_address == each.value.address
      error_message = "The inventory lists ${each.key} as ${coalesce(each.value.address, "-")}, but its Floating IP is ${self.ip_address}. Allocate new addresses through egress_reserved first, then copy the allocated address into the inventory."
    }
  }
}

resource "hcloud_floating_ip_assignment" "egress" {
  for_each       = local.egress
  floating_ip_id = hcloud_floating_ip.egress[each.key].id
  server_id      = var.mail_nodes[local.node_of[each.key]].id
}

# PTR = hostname = EHLO name.
resource "hcloud_rdns" "egress" {
  for_each       = local.egress
  floating_ip_id = hcloud_floating_ip.egress[each.key].id
  ip_address     = hcloud_floating_ip.egress[each.key].ip_address
  dns_ptr        = each.key
}

# Inbound MX hosts (mx1, mx2) answer FCrDNS checks too.
resource "hcloud_rdns" "node" {
  for_each   = var.mail_nodes
  server_id  = each.value.id
  ip_address = each.value.ipv4
  dns_ptr    = "${each.key}.${var.zone}"
}

output "ptr" {
  description = "PTR name by egress hostname (equal by construction; asserted by the module tests)."
  value       = { for h, r in hcloud_rdns.egress : h => r.dns_ptr }
}

output "node_ptr" {
  description = "PTR name of each mail node's own address."
  value       = { for k, r in hcloud_rdns.node : k => r.dns_ptr }
}

output "addresses" {
  description = "Allocated address by egress hostname; copy new ones into the inventory."
  value       = { for h, f in hcloud_floating_ip.egress : h => f.ip_address }
}

output "assignment" {
  description = "Mail node holding each egress hostname (KumoMTA binds the address there)."
  value       = local.node_of
}

output "node_patches" {
  description = "Talos config patches by mail node: its Floating IPs as /32 addresses on the public interface."
  value = {
    for n in local.nodes : n => [yamlencode({
      machine = {
        network = {
          interfaces = [{
            interface = "eth0"
            dhcp      = true
            addresses = sort([for h in local.hosts : "${hcloud_floating_ip.egress[h].ip_address}/32" if local.node_of[h] == n])
          }]
        }
      }
    })]
  }
}
