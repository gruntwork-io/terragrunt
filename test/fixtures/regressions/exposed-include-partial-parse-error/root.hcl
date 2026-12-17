dependency "dep" {
  config_path = "${get_terragrunt_dir()}/../unreachable-dep"
}

locals {
  common = "shared"
}

inputs = {
  dep_value = dependency.dep.outputs.value
}
