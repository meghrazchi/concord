# Outbound SMTP (25) is open only on the mail firewall; the node firewall,
# which every server carries, has outbound rules (so the default is deny) and
# none for 25.

mock_provider "hcloud" {}

variables {
  cluster = "concord-test"
}

run "smtp_only_from_mail_nodes" {
  command = apply
  assert {
    condition     = !contains(output.rules.nodes_out, "tcp/25") && length(output.rules.nodes_out) > 0
    error_message = "The node firewall must have outbound rules (deny by default) and none for tcp/25."
  }
  assert {
    condition     = output.rules.mail_out == tolist(["tcp/25"])
    error_message = "The mail firewall must open outbound tcp/25 and nothing else."
  }
  assert {
    condition     = join(" ", [for a in hcloud_firewall.mail.apply_to : a.label_selector]) == "cluster=concord-test,role=mail"
    error_message = "The mail firewall must apply only to mail nodes."
  }
  assert {
    condition     = alltrue([for r in hcloud_firewall.nodes.rule : !(r.direction == "in" && contains(coalesce(r.source_ips, []), "0.0.0.0/0") && r.protocol != "icmp")])
    error_message = "The node firewall must not open a TCP or UDP port to the whole Internet."
  }
}

run "admin_ports_closed_without_admin_cidrs" {
  command = apply
  assert {
    condition     = length([for r in hcloud_firewall.nodes.rule : r if r.direction == "in" && r.protocol == "tcp"]) == 0
    error_message = "Without admin_cidrs the Talos and Kubernetes APIs must not be reachable."
  }
}

run "admin_ports_only_from_admin_cidrs" {
  command = apply
  variables {
    admin_cidrs = ["198.51.100.0/28"]
  }
  assert {
    condition     = alltrue([for r in hcloud_firewall.nodes.rule : r.source_ips == toset(["198.51.100.0/28"]) if r.direction == "in" && r.protocol == "tcp"])
    error_message = "The Talos and Kubernetes APIs must be open only to admin_cidrs."
  }
}
