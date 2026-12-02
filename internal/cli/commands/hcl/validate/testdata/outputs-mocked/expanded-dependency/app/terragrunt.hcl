dependency "svc" {
  expansion {
    for_each = toset(["a", "b"])
  }

  config_path = "../${each.key}"

  mock_outputs = {
    id = "${each.key}-mock"
  }
}

inputs = {
  id   = dependency.svc["a"].outputs.id
  name = dependency.svc["b"].outputs.name
}
