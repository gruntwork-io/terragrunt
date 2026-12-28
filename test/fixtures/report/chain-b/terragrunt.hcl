terraform {
  source = "."
}

dependency "chain_a" {
  config_path = "../chain-a"
}

inputs = {
  chain_a_value = dependency.chain_a.outputs.value
}
