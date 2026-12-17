include "root" {
  path = find_in_parent_folders("root.hcl")
}

dependency "dep" {
  config_path = "../dep"

  mock_outputs = {
    name = "mock"
  }
}

generate "provider" {
  path      = "provider.tf"
  if_exists = "overwrite"
  contents  = file("../provider.tf")
}

terraform {
  before_hook "check" {
    commands = ["plan"]
    execute  = ["echo", mark_as_read("../check.txt")]
  }
}

inputs = {
  message = yamldecode(file("../config.yml")).message
  name    = dependency.dep.outputs.name
}
