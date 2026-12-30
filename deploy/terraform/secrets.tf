# The admin token, and a control token and callback secret per consumer. Generated once and
# written with a write-only argument, so the values are in Secrets Manager only: not in
# Terraform state, plans or logs. Rotate them in Secrets Manager (README.md, "Rotate a secret");
# Terraform does not write them again unless secret_string_wo_version changes.

ephemeral "random_password" "generated" {
  for_each = local.generated_secrets

  length  = 48
  special = false
}

resource "aws_secretsmanager_secret" "generated" {
  for_each = local.generated_secrets

  name                    = "${local.name}/${each.value}"
  description             = "GosSIP ${var.environment}: ${each.value}"
  recovery_window_in_days = 7
}

resource "aws_secretsmanager_secret_version" "generated" {
  for_each = local.generated_secrets

  secret_id                = aws_secretsmanager_secret.generated[each.key].id
  secret_string_wo         = ephemeral.random_password.generated[each.key].result
  secret_string_wo_version = 1
}

# Issued by Grafana Cloud, so the value is put in by hand (README.md, "Telemetry").
resource "aws_secretsmanager_secret" "otel_headers" {
  count = var.otel == null ? 0 : 1

  name                    = "${local.name}/otel-headers"
  description             = "GosSIP ${var.environment}: OTLP export headers (Authorization=Basic%20...)"
  recovery_window_in_days = 7
}

locals {
  # File name under /run/secrets => ARN, for the deploy script.
  secret_arns = merge(
    { for k, s in aws_secretsmanager_secret.generated : k => s.arn },
    { for s in aws_secretsmanager_secret.otel_headers : "otel_headers" => s.arn },
  )
}
