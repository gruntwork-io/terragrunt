dependency "vpc" {
  config_path = "../vpc"
}

inputs = {
  vpc_id = try(dependency.vpc.outputs.vpc_id, "none")
}
