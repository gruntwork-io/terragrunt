variable "vpc_id" {
  type = string
}

variable "secret" {
  type = string
}

output "vpc_id" {
  value = var.vpc_id
}

output "secret" {
  value = var.secret
}
