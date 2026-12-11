# Plan-only checks of the core's key encryption key: it is never exportable
# or deletable, and the policy allows encrypt and decrypt with that key only.
mock_provider "vault" {}

run "key_is_protected" {
  command = plan

  assert {
    condition     = vault_transit_secret_backend_key.kek.deletion_allowed == false && vault_transit_secret_backend_key.kek.exportable == false
    error_message = "the key encryption key must be neither deletable nor exportable"
  }
  assert {
    condition     = vault_transit_secret_backend_key.kek.type == "aes256-gcm96"
    error_message = "the key must be AES-256-GCM"
  }
}

run "policy_allows_wrap_and_unwrap_only" {
  command = plan

  assert {
    condition     = strcontains(vault_policy.core_keys.policy, "transit/encrypt/concord-kek") && strcontains(vault_policy.core_keys.policy, "transit/decrypt/concord-kek")
    error_message = "the policy must allow encrypt and decrypt with the key"
  }
  assert {
    condition     = !strcontains(vault_policy.core_keys.policy, "rewrap") && !strcontains(vault_policy.core_keys.policy, "rotate") && !strcontains(vault_policy.core_keys.policy, "export") && !strcontains(vault_policy.core_keys.policy, "*")
    error_message = "the policy must not grant rewrap, rotate, export or wildcards"
  }
}

run "role_is_bound_to_the_core_service_account" {
  command = plan

  assert {
    condition     = vault_kubernetes_auth_backend_role.core.bound_service_account_names == toset(["concord-core"]) && vault_kubernetes_auth_backend_role.core.bound_service_account_namespaces == toset(["concord"])
    error_message = "only the core's service account in its namespace may log in"
  }
  assert {
    condition     = vault_kubernetes_auth_backend_role.core.audience == "openbao"
    error_message = "the role must require the openbao audience"
  }
}
