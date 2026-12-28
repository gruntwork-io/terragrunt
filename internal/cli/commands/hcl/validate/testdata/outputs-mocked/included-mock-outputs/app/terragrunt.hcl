include "root" {
  path = find_in_parent_folders("root.hcl")
}

inputs = {
  vpc_id = dependency.vpc.outputs.vpc_id
}
