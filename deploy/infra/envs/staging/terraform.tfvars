# Staging: tier S layout (three Talos nodes run the control plane and every
# workload, plus one mail node with one warmed address for seed mailboxes).
cluster = "concord-staging"
zone    = "staging.concord.example"

talos_version      = "v1.14.7"
kubernetes_version = "v1.36.7"
talos_schematic    = "replace-at-bootstrap"

schedule_on_control_planes = true

nodes = {
  cp-fsn1 = { role = "controlplane", location = "fsn1", server_type = "ccx13", ingress = true }
  cp-nbg1 = { role = "controlplane", location = "nbg1", server_type = "ccx13", ingress = true }
  cp-hel1 = { role = "controlplane", location = "hel1", server_type = "ccx13", ingress = true }
  mx1     = { role = "mail", location = "fsn1", server_type = "ccx13" }
}
