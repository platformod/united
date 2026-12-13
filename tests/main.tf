terraform {
  # Partial configuration: the harness supplies address, lock_address, and
  # unlock_address through -backend-config. Keeping them out of the file lets
  # the same fixture target a disposable server and seeded group.
  backend "http" {}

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
