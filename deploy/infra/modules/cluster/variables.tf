variable "cluster" {
  description = "Cluster name (server name prefix and the cluster=<name> label)."
  type        = string
}

variable "network_id" {
  description = "Private Network the servers join (module network)."
  type        = string
}

variable "nodes_subnet" {
  description = "Subnet of the servers; the Kubernetes API load balancer takes its .254."
  type        = string
}

variable "nodes" {
  description = "Servers by short name. role is controlplane, worker or mail; ingress marks the targets of the HTTPS and submission load balancers."
  type = map(object({
    role        = string
    location    = string
    server_type = string
    ingress     = optional(bool, false)
  }))

  validation {
    condition     = alltrue([for n in values(var.nodes) : contains(["controlplane", "worker", "mail"], n.role)])
    error_message = "Every node's role is controlplane, worker or mail."
  }
  validation {
    condition     = alltrue([for n in values(var.nodes) : contains(["fsn1", "nbg1", "hel1"], n.location)])
    error_message = "Nodes run in the eu-central locations fsn1, nbg1 and hel1 (ADR-029)."
  }
  # Quorum placement (ADR-029): three control planes, one per location, so
  # losing any one location leaves a majority.
  validation {
    condition = (
      length([for n in values(var.nodes) : n if n.role == "controlplane"]) == 3 &&
      length(distinct([for n in values(var.nodes) : n.location if n.role == "controlplane"])) == 3
    )
    error_message = "There must be exactly three control-plane nodes, each in a different location."
  }
  validation {
    condition     = length([for n in values(var.nodes) : n if n.role == "mail"]) >= 1
    error_message = "At least one mail node is required (KumoMTA and Stalwart run only there)."
  }
}

variable "talos_version" {
  description = "Talos version of the image and the generated configuration, for example v1.14.7."
  type        = string
}

variable "talos_schematic" {
  description = "Talos Image Factory schematic ID of the snapshot (label talos-schematic on the image)."
  type        = string
}

variable "kubernetes_version" {
  description = "Kubernetes version, for example v1.36.7."
  type        = string
}

variable "talos_secrets_file" {
  description = "SOPS-encrypted `talosctl gen secrets` bundle (age; .sops.yaml). Read only as an ephemeral value."
  type        = string
}

variable "schedule_on_control_planes" {
  description = "Run workloads on the control planes (tier S: three nodes run everything)."
  type        = bool
  default     = false
}

variable "node_patches" {
  description = "Extra Talos config patches by node name (the mail module's Floating IP addresses)."
  type        = map(list(string))
  default     = {}
}
