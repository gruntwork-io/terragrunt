locals {
  provider = mark_as_read("../provider.tf")
}

generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file(local.provider)
}
