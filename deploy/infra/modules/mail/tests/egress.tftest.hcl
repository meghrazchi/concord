# Every egress hostname of every environment's inventory (the file the
# environment's egress.auto.tfvars.json names) gets exactly one Floating IP
# whose PTR is the hostname, and an inventory address that differs from the
# allocated one fails. Offline: the hcloud provider is mocked.

mock_provider "hcloud" {
  mock_resource "hcloud_floating_ip" {
    defaults = { id = "7", ip_address = "192.0.2.10" }
  }
}

variables {
  zone = "concord.example"
  mail_nodes = {
    mx1 = { id = "1", location = "fsn1", ipv4 = "203.0.113.10" }
    mx2 = { id = "2", location = "nbg1", ipv4 = "203.0.113.11" }
  }
}

run "prod_ptr_per_hostname" {
  command = plan
  variables {
    inventory_file   = "../../envs/prod/${jsondecode(file("../../envs/prod/egress.auto.tfvars.json")).egress_inventory_file}"
    reserved         = ["tx9.mail.concord.example"]
    verify_addresses = false
  }
  assert {
    condition     = length(hcloud_rdns.egress) == length(jsondecode(file(var.inventory_file)).ips) + 1
    error_message = "Not every prod egress hostname (inventory and reserved) has a PTR record."
  }
  assert {
    condition     = alltrue([for e in jsondecode(file(var.inventory_file)).ips : hcloud_rdns.egress[lower(trimsuffix(e.hostname, "."))].dns_ptr == lower(trimsuffix(e.hostname, "."))])
    error_message = "An inventory hostname has no PTR equal to it (the EHLO name)."
  }
  assert {
    condition     = hcloud_rdns.egress["tx9.mail.concord.example"].dns_ptr == "tx9.mail.concord.example"
    error_message = "A reserved hostname has no PTR."
  }
  assert {
    condition     = length(distinct(values(local.node_of))) == 2
    error_message = "Egress addresses are not spread over the mail nodes."
  }
  assert {
    condition     = hcloud_rdns.node["mx1"].dns_ptr == "mx1.concord.example"
    error_message = "A mail node's own address has no PTR <node>.<zone>."
  }
}

run "staging_ptr_per_hostname" {
  command = plan
  variables {
    inventory_file   = "../../envs/staging/${jsondecode(file("../../envs/staging/egress.auto.tfvars.json")).egress_inventory_file}"
    verify_addresses = false
  }
  assert {
    condition     = length(hcloud_rdns.egress) == length(jsondecode(file(var.inventory_file)).ips)
    error_message = "Not every staging egress hostname has a PTR record."
  }
  assert {
    condition     = alltrue([for e in jsondecode(file(var.inventory_file)).ips : hcloud_rdns.egress[lower(trimsuffix(e.hostname, "."))].dns_ptr == lower(trimsuffix(e.hostname, "."))])
    error_message = "A staging inventory hostname has no PTR equal to it."
  }
}

run "inventory_address_must_match_allocation" {
  command = plan
  variables {
    inventory_file = "tests/fixtures/mismatch.json"
  }
  expect_failures = [hcloud_floating_ip.egress]
}

run "matching_address_applies" {
  command = apply
  variables {
    inventory_file = "tests/fixtures/match.json"
  }
  assert {
    condition     = output.addresses["tx1.mail.concord.example"] == "192.0.2.10" && output.ptr["tx1.mail.concord.example"] == "tx1.mail.concord.example"
    error_message = "A hostname in another case or with a trailing dot must still get its PTR in canonical form."
  }
  assert {
    condition     = strcontains(output.node_patches[output.assignment["tx1.mail.concord.example"]][0], "192.0.2.10/32")
    error_message = "The assigned mail node's Talos patch does not configure its Floating IP."
  }
}
