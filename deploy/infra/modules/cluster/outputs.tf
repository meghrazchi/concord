output "nodes" {
  description = "Servers by short name: ID, role, location and addresses."
  value = {
    for k, n in var.nodes : k => {
      id         = hcloud_server.node[k].id
      role       = n.role
      location   = n.location
      ipv4       = hcloud_server.node[k].ipv4_address
      ipv6       = hcloud_server.node[k].ipv6_address
      private_ip = one([for net in hcloud_server.node[k].network : net.ip])
    }
  }
}

output "mail_nodes" {
  description = "The mail nodes (input of the mail module)."
  value = {
    for k, n in var.nodes : k => {
      id       = hcloud_server.node[k].id
      location = n.location
      ipv4     = hcloud_server.node[k].ipv4_address
      ipv6     = hcloud_server.node[k].ipv6_address
    } if n.role == "mail"
  }
}

output "kubernetes_endpoint" {
  description = "Cluster endpoint (private load balancer)."
  value       = local.endpoint
}
