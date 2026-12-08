# Talos Linux Kubernetes cluster on Hetzner Cloud (ADR-017, ADR-029):
# three control-plane nodes, one per location, workers, and the mail nodes
# (workers tainted concord.io/mail=true:NoSchedule). Machine configuration
# is applied over the Talos API, never through user_data, so no secret is
# stored in the OpenTofu state or in the Hetzner API:
# - the cluster secrets bundle (`talosctl gen secrets`) is a SOPS file
#   encrypted to age keys (.sops.yaml), read as an *ephemeral* resource;
# - the machine configurations and the client certificate are ephemeral
#   too, and reach the Talos API through write-only attributes.
# New servers boot the Talos image into maintenance mode and wait for the
# configuration; etcd is bootstrapped once on the first control plane.

terraform {
  required_version = ">= 1.11"
  required_providers {
    hcloud = { source = "hetznercloud/hcloud", version = "~> 1.71" }
    talos  = { source = "siderolabs/talos", version = "~> 0.12.0" }
    sops   = { source = "carlpett/sops", version = "~> 1.4" }
  }
}

locals {
  control_planes = { for k, n in var.nodes : k => n if n.role == "controlplane" }
  first_cp       = sort(keys(local.control_planes))[0]
  api_ip         = cidrhost(var.nodes_subnet, 254)
  endpoint       = "https://${local.api_ip}:6443"
  roles          = toset([for n in values(var.nodes) : n.role])
}

data "hcloud_image" "talos" {
  with_selector     = "os=talos,talos-version=${var.talos_version},talos-schematic=${var.talos_schematic}"
  with_architecture = "x86"
  most_recent       = true
}

resource "hcloud_placement_group" "role" {
  for_each = local.roles
  name     = "${var.cluster}-${each.key}"
  type     = "spread"
  labels   = { managed-by = "opentofu", cluster = var.cluster }
}

resource "hcloud_server" "node" {
  for_each           = var.nodes
  name               = "${var.cluster}-${each.key}"
  server_type        = each.value.server_type
  location           = each.value.location
  image              = data.hcloud_image.talos.id
  placement_group_id = hcloud_placement_group.role[each.value.role].id
  delete_protection  = true
  rebuild_protection = true
  # The labels select the firewalls (module firewall) and load balancer
  # targets (module load-balancers).
  labels = {
    managed-by = "opentofu"
    cluster    = var.cluster
    role       = each.value.role
    ingress    = tostring(each.value.ingress)
  }

  public_net {
    ipv4_enabled = true
    ipv6_enabled = true
  }

  network {
    network_id = var.network_id
  }

  lifecycle {
    # Talos upgrades run in place (talosctl upgrade), never as a rebuild.
    ignore_changes = [image]
  }
}

# Kubernetes API: a private-only load balancer in front of the control planes.
resource "hcloud_load_balancer" "api" {
  name               = "${var.cluster}-kube-api"
  load_balancer_type = "lb11"
  location           = local.control_planes[local.first_cp].location
  delete_protection  = true
  labels             = { managed-by = "opentofu", cluster = var.cluster }
}

resource "hcloud_load_balancer_network" "api" {
  load_balancer_id        = hcloud_load_balancer.api.id
  network_id              = var.network_id
  ip                      = local.api_ip
  enable_public_interface = false
}

resource "hcloud_load_balancer_target" "api" {
  type             = "label_selector"
  load_balancer_id = hcloud_load_balancer.api.id
  label_selector   = "cluster=${var.cluster},role=controlplane"
  use_private_ip   = true
  depends_on       = [hcloud_load_balancer_network.api]
}

resource "hcloud_load_balancer_service" "api" {
  load_balancer_id = hcloud_load_balancer.api.id
  protocol         = "tcp"
  listen_port      = 6443
  destination_port = 6443
  health_check {
    protocol = "tcp"
    port     = 6443
    interval = 5
    timeout  = 3
    retries  = 3
  }
}

# --- Talos configuration (secrets stay ephemeral) ---

ephemeral "sops_file" "talos" {
  source_file = var.talos_secrets_file
}

locals {
  # `talosctl gen secrets` bundle -> the provider's machine_secrets shape.
  bundle = yamldecode(ephemeral.sops_file.talos.raw)
  machine_secrets = {
    cluster = { id = local.bundle.cluster.id, secret = local.bundle.cluster.secret }
    secrets = {
      bootstrap_token             = local.bundle.secrets.bootstraptoken
      secretbox_encryption_secret = local.bundle.secrets.secretboxencryptionsecret
      aescbc_encryption_secret    = try(local.bundle.secrets.aescbcencryptionsecret, null)
    }
    trustdinfo = { token = local.bundle.trustdinfo.token }
    certs = {
      etcd               = { cert = local.bundle.certs.etcd.crt, key = local.bundle.certs.etcd.key }
      k8s                = { cert = local.bundle.certs.k8s.crt, key = local.bundle.certs.k8s.key }
      k8s_aggregator     = { cert = local.bundle.certs.k8saggregator.crt, key = local.bundle.certs.k8saggregator.key }
      k8s_serviceaccount = { key = local.bundle.certs.k8sserviceaccount.key }
      os                 = { cert = local.bundle.certs.os.crt, key = local.bundle.certs.os.key }
    }
  }
}

ephemeral "talos_machine_configuration" "this" {
  for_each           = toset(["controlplane", "worker"])
  cluster_name       = var.cluster
  cluster_endpoint   = local.endpoint
  machine_type       = each.key
  machine_secrets    = local.machine_secrets
  talos_version      = var.talos_version
  kubernetes_version = var.kubernetes_version
  docs               = false
  examples           = false
}

ephemeral "talos_client_configuration" "this" {
  cluster_name    = var.cluster
  machine_secrets = local.machine_secrets
}

locals {
  # Patches are not secret: they are stored in the state and show in plans.
  common_patch = yamlencode({
    machine = {
      kubelet  = { nodeIP = { validSubnets = [var.nodes_subnet] } }
      features = { kubePrism = { enabled = true, port = 7445 } }
      time     = { servers = ["ntp1.hetzner.de", "ntp2.hetzner.com", "ntp3.hetzner.net"] }
    }
    cluster = {
      # Cilium (kube-proxy replacement, WireGuard) and the Hetzner cloud
      # controller manager are installed by Argo CD (deploy/gitops).
      network               = { cni = { name = "none" } }
      proxy                 = { disabled = true }
      externalCloudProvider = { enabled = true }
    }
  })
  role_patch = {
    controlplane = yamlencode({
      cluster = {
        etcd                           = { advertisedSubnets = [var.nodes_subnet] }
        apiServer                      = { certSANs = [local.api_ip] }
        allowSchedulingOnControlPlanes = var.schedule_on_control_planes
      }
    })
    worker = yamlencode({ machine = { nodeLabels = { "concord.io/pool" = "app" } } })
    mail = yamlencode({
      machine = {
        nodeLabels = { "concord.io/pool" = "mail" }
        nodeTaints = { "concord.io/mail" = "true:NoSchedule" }
      }
    })
  }
  node_patch = {
    for k, n in var.nodes : k => yamlencode({
      machine = merge(
        { network = { hostname = "${var.cluster}-${k}" } },
        n.ingress ? { nodeLabels = { "concord.io/ingress" = "true" } } : {},
      )
    })
  }
}

resource "talos_machine_configuration_apply" "node" {
  for_each                       = var.nodes
  client_configuration_wo        = ephemeral.talos_client_configuration.this.client_configuration
  machine_configuration_input_wo = ephemeral.talos_machine_configuration.this[each.value.role == "controlplane" ? "controlplane" : "worker"].machine_configuration
  node                           = hcloud_server.node[each.key].ipv4_address
  endpoint                       = hcloud_server.node[each.key].ipv4_address
  config_patches = concat(
    [local.common_patch, local.role_patch[each.value.role], local.node_patch[each.key]],
    lookup(var.node_patches, each.key, []),
  )
}

resource "talos_machine_bootstrap" "this" {
  client_configuration_wo = ephemeral.talos_client_configuration.this.client_configuration
  node                    = hcloud_server.node[local.first_cp].ipv4_address
  endpoint                = hcloud_server.node[local.first_cp].ipv4_address
  depends_on              = [talos_machine_configuration_apply.node]
}
