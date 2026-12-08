# tflint for deploy/infra (scripts/check-infra.sh, infra.yml). Only the
# bundled terraform ruleset: it needs no plugin download, so it runs offline.
config {
  call_module_type = "local"
}

plugin "terraform" {
  enabled = true
  preset  = "all"
}

# Modules hold their variables beside the resources in main.tf on purpose
# (one file per small module); roots use the standard layout.
rule "terraform_standard_module_structure" {
  enabled = false
}
