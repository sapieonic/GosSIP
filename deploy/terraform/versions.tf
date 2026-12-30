terraform {
  # 1.11 for write-only arguments: generated secrets go to Secrets Manager, never into state.
  required_version = ">= 1.11.0"

  # State lives in S3 under its own key, one per environment. The settings are given at init:
  #   cp backend.hcl.example backend.hcl   # then edit
  #   terraform init -backend-config=backend.hcl
  # CI runs `init -backend=false` and never touches state.
  backend "s3" {
    encrypt      = true
    use_lockfile = true
  }

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
  }
}

# Credentials come from the usual AWS chain (AWS_PROFILE, SSO, env keys).
provider "aws" {
  region = local.region

  # Refuses to plan or apply with credentials of any other account.
  allowed_account_ids = [var.aws_account_id]

  default_tags {
    tags = {
      Project     = "gossip"
      Environment = var.environment
      ManagedBy   = "terraform"
      Module      = "deploy/terraform"
    }
  }
}
