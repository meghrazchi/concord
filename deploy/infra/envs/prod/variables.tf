variable "cluster" {
  description = "Cluster name (resource prefix and server label)."
  type        = string
}

variable "zone" {
  description = "Platform DNS zone (deploy/dns); mail node PTRs are <node>.<zone>."
  type        = string
}

variable "nodes" {
  description = "Servers by short name; mail nodes are named after their MX host (mx1, mx2)."
  type = map(object({
    role        = string
    location    = string
    server_type = string
    ingress     = optional(bool, false)
  }))
}

variable "schedule_on_control_planes" {
  description = "Run workloads on the control planes."
  type        = bool
  default     = false
}

variable "talos_version" {
  description = "Talos version."
  type        = string
}

variable "talos_schematic" {
  description = "Talos Image Factory schematic ID of the Hetzner snapshot."
  type        = string
}

variable "kubernetes_version" {
  description = "Kubernetes version."
  type        = string
}

variable "admin_cidrs" {
  description = "Sources allowed to reach the Talos and Kubernetes APIs (operators' VPN, the applying runner)."
  type        = list(string)
  default     = []
}

variable "load_balancer_location" {
  description = "Location of the HTTPS and submission load balancers."
  type        = string
  default     = "fsn1"
}

variable "egress_inventory_file" {
  description = "Egress inventory, relative to this directory (egress.auto.tfvars.json)."
  type        = string
}

variable "egress_reserved" {
  description = "Egress hostnames allocated before they enter the inventory (egress.auto.tfvars.json)."
  type        = list(string)
  default     = []
}

variable "egress_node" {
  description = "Optional pinning of egress hostnames to mail nodes."
  type        = map(string)
  default     = {}
}

variable "object_storage_endpoint" {
  description = "Hetzner Object Storage endpoint (host name) of the buckets."
  type        = string
  default     = "fsn1.your-objectstorage.com"
}

variable "object_storage_region" {
  description = "Object Storage region."
  type        = string
  default     = "fsn1"
}
