# Hetzner Cloud Firewalls (ADR-029 "as a second layer outside the node"; the
# Cilium host policies are the first). Deny by default:
# - inbound: nothing is open except what a rule below lists;
# - outbound: once a firewall applied to a server has an outbound rule,
#   everything else outbound is dropped, so SMTP (25) leaves only the mail
#   nodes, which carry the extra "mail" firewall.
# Firewalls attach by label (cluster=<name>, role=mail), so a server is
# covered from the moment it is created. Private Network traffic is not
# filtered by Hetzner; the load balancers reach the nodes over it.
terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
  }
}

variable "cluster" {
  description = "Cluster name; servers carry the label cluster=<name>."
  type        = string
}

variable "admin_cidrs" {
  description = "Sources allowed to reach the Talos API (50000) and the Kubernetes API (6443): the operators' VPN and the runner that applies deploy/infra. Empty closes both."
  type        = list(string)
  default     = []
}

locals {
  anywhere = ["0.0.0.0/0", "::/0"]
  # Outbound that every node needs: DNS, NTP, HTTP(S) for images and APIs.
  egress = [
    { protocol = "udp", port = "53", why = "DNS" },
    { protocol = "tcp", port = "53", why = "DNS over TCP" },
    { protocol = "udp", port = "123", why = "NTP" },
    { protocol = "tcp", port = "80", why = "HTTP (ACME HTTP-01 self-checks, package mirrors)" },
    { protocol = "tcp", port = "443", why = "HTTPS (registries, Talos discovery, provider APIs)" },
  ]
  # Inbound mail (Stalwart on the mail nodes' own addresses, hostNetwork).
  mail_in = [
    { port = "25", why = "SMTP (MX)" },
    { port = "465", why = "SMTP submission, implicit TLS" },
    { port = "587", why = "SMTP submission, STARTTLS" },
    { port = "993", why = "IMAPS" },
    { port = "995", why = "POP3S" },
  ]
}

resource "hcloud_firewall" "nodes" {
  name   = "${var.cluster}-nodes"
  labels = { managed-by = "opentofu", cluster = var.cluster }

  dynamic "rule" {
    for_each = length(var.admin_cidrs) > 0 ? ["50000", "6443"] : []
    content {
      description = rule.value == "50000" ? "Talos API from admins" : "Kubernetes API from admins"
      direction   = "in"
      protocol    = "tcp"
      port        = rule.value
      source_ips  = var.admin_cidrs
    }
  }

  rule {
    description = "ICMP (path MTU discovery, diagnostics)"
    direction   = "in"
    protocol    = "icmp"
    source_ips  = local.anywhere
  }

  dynamic "rule" {
    for_each = local.egress
    content {
      description     = rule.value.why
      direction       = "out"
      protocol        = rule.value.protocol
      port            = rule.value.port
      destination_ips = local.anywhere
    }
  }

  rule {
    description     = "ICMP out"
    direction       = "out"
    protocol        = "icmp"
    destination_ips = local.anywhere
  }

  apply_to {
    label_selector = "cluster=${var.cluster}"
  }
}

resource "hcloud_firewall" "mail" {
  name   = "${var.cluster}-mail"
  labels = { managed-by = "opentofu", cluster = var.cluster }

  dynamic "rule" {
    for_each = local.mail_in
    content {
      description = rule.value.why
      direction   = "in"
      protocol    = "tcp"
      port        = rule.value.port
      source_ips  = local.anywhere
    }
  }

  # The only place outbound SMTP is allowed (KumoMTA egress; the account-level
  # port 25 unblock is a bootstrap step).
  rule {
    description     = "SMTP delivery to other MTAs"
    direction       = "out"
    protocol        = "tcp"
    port            = "25"
    destination_ips = local.anywhere
  }

  apply_to {
    label_selector = "cluster=${var.cluster},role=mail"
  }
}

output "rules" {
  description = "Open ports by firewall, for tests and reviews."
  value = {
    nodes_out = sort([for r in hcloud_firewall.nodes.rule : "${r.protocol}/${coalesce(r.port, "-")}" if r.direction == "out"])
    mail_out  = sort([for r in hcloud_firewall.mail.rule : "${r.protocol}/${coalesce(r.port, "-")}" if r.direction == "out"])
    mail_in   = sort([for r in hcloud_firewall.mail.rule : "${r.protocol}/${coalesce(r.port, "-")}" if r.direction == "in"])
  }
}
