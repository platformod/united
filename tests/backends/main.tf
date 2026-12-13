# The migration fixture. The harness copies this file into a work directory and
# supplies a backend.tf that starts as "local" and is replaced with "http" to
# exercise terraform init -migrate-state.

terraform {
  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "3.6.0"
    }
  }
}

variable "changer" {
  type    = string
  default = "foo"
}

resource "random_pet" "whee" {
  keepers = {
    changer = var.changer
  }
}
