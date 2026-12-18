terraform {
  source = "${get_repo_root()}/catalog/modules/app"
}

inputs = {
  name = "app"
}
