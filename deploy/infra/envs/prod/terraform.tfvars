# Production: tier M layout (ARCHITECTURE.md section 8). Server types are
# chosen from Hetzner's current catalogue at bootstrap (ADR-029).
cluster = "concord-prod"
zone    = "concord.example"

talos_version      = "v1.14.7"
kubernetes_version = "v1.36.7"
# Image Factory schematic of the Hetzner snapshot (bootstrap step 5).
talos_schematic = "replace-at-bootstrap"

nodes = {
  cp-fsn1 = { role = "controlplane", location = "fsn1", server_type = "ccx23" }
  cp-nbg1 = { role = "controlplane", location = "nbg1", server_type = "ccx23" }
  cp-hel1 = { role = "controlplane", location = "hel1", server_type = "ccx23" }
  w-fsn1  = { role = "worker", location = "fsn1", server_type = "ccx33", ingress = true }
  w-nbg1  = { role = "worker", location = "nbg1", server_type = "ccx33", ingress = true }
  w-hel1  = { role = "worker", location = "hel1", server_type = "ccx33", ingress = true }
  mx1     = { role = "mail", location = "fsn1", server_type = "ccx23" }
  mx2     = { role = "mail", location = "nbg1", server_type = "ccx23" }
}
