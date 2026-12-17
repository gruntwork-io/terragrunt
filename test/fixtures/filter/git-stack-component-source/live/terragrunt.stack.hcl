unit "app" {
  source = "../catalog/units/app"
  path   = "app"
}

unit "off" {
  source  = "${get_repo_root()}/catalog/units/off"
  path    = "off"
  enabled = false
}

stack "data" {
  source = "${get_repo_root()}/catalog/stacks/data"
  path   = "data"
}
