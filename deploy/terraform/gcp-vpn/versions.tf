terraform {
  required_version = ">= 1.11.0"

  # Its own state key: the AWS module is applied without Google credentials. This state holds the
  # tunnels' pre-shared keys (the AWS provider has no way to leave them out), so keep the bucket
  # private.
  backend "s3" {
    encrypt      = true
    use_lockfile = true
  }

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
}

provider "aws" {
  region              = "ap-south-1"
  allowed_account_ids = [var.aws_account_id]

  default_tags {
    tags = {
      Project     = "gossip"
      Environment = var.environment
      ManagedBy   = "terraform"
      Module      = "deploy/terraform/gcp-vpn"
    }
  }
}

# Credentials: `gcloud auth application-default login`.
provider "google" {
  project = var.gcp_project
  region  = var.gcp_region
}
