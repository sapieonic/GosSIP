terraform {
  # 1.10 for the S3 backend's lock file (use_lockfile).
  required_version = ">= 1.10.0"

  # State lives in S3 under its own key, so this module is planned and applied on its own and
  # never sees another module's resources (../README.md, "Apply"). The bucket and region are
  # given at init:
  #   terraform init -backend-config="bucket=<state bucket>" -backend-config="region=<region>"
  # The backend authenticates with the usual AWS chain (AWS_PROFILE, SSO, env keys); the
  # Grafana token below is separate. CI runs `init -backend=false` and never touches state.
  backend "s3" {
    key          = "gossip/grafana/terraform.tfstate"
    encrypt      = true
    use_lockfile = true
  }

  required_providers {
    grafana = {
      source  = "grafana/grafana"
      version = "~> 4.0"
    }
  }
}

# Auth from the environment, so no secret lands in version control:
#   export GRAFANA_URL="https://<stack>.grafana.net"
#   export GRAFANA_AUTH="<service account token: dashboards and alerting writer>"
provider "grafana" {
  # App-platform resources (the dashboard) live in the "stacks-<id>" namespace on Grafana
  # Cloud; without the stack id they are refused with 403.
  stack_id = var.stack_id
}
