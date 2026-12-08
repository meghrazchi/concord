output "dns_addresses" {
  description = "Addresses deploy/dns publishes (platform.json environments.<env>): load balancers and mail nodes."
  value = {
    ingress    = module.load_balancers.addresses["ingress"]
    submission = module.load_balancers.addresses["submission"]
    mail_nodes = { for k, n in module.cluster.mail_nodes : k => { ipv4 = n.ipv4, ipv6 = n.ipv6 } }
  }
}

output "egress_addresses" {
  description = "Allocated egress address by hostname; a reserved hostname enters the inventory with this address."
  value       = module.mail.addresses
}

output "egress_assignment" {
  description = "Mail node holding each egress address (KumoMTA binds it there)."
  value       = module.mail.assignment
}

output "kubernetes_endpoint" {
  description = "Kubernetes API endpoint (private)."
  value       = module.cluster.kubernetes_endpoint
}
