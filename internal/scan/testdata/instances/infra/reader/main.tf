terraform {
  backend "s3" {
    key = "reader.tfstate"
  }
}

data "terraform_remote_state" "api" {
  backend = "s3"
  config = {
    bucket = "acme-state"
    key    = "api/production.tfstate"
  }
}
