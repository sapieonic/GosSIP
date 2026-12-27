# The application layer: an SSM document that carries the edge's configuration and image, and an
# association that runs it on the host. A change to either deploys on `terraform apply`, and the
# apply waits for the result. The host script (files/gossip-deploy.sh) does nothing when the
# running release is already the wanted one, and goes back to the previous one when the new one
# is not healthy.

locals {
  release_env = var.image == null ? {} : {
    IMAGE       = "${aws_ecr_repository.gossip.repository_url}@${var.image.digest}"
    REGISTRY    = split("/", aws_ecr_repository.gossip.repository_url)[0]
    VERSION     = var.image.version
    REGION      = local.region
    MEMORY_MIB  = var.container_memory_mib
    GOMEMLIMIT  = "${floor(var.container_memory_mib * 0.9)}MiB"
    CONTROL_URL = "http://${local.private_ip}:${local.control_port}"
    OPS_URL     = "http://${local.private_ip}:${local.ops_port}"
    SMOKE_TOKEN = "${sort(keys(var.consumers))[0]}_tokens"
  }

  deploy_files = {
    "gossip.env"       = join("", [for k, v in merge(local.managed_env, var.extra_env) : "${k}=${v}\n"])
    "release.env"      = join("", [for k, v in local.release_env : "${k}='${v}'\n"])
    "secrets.list"     = join("", [for k, arn in local.secret_arns : "${k} ${arn}\n"])
    "gossip-run.sh"    = file("${path.module}/files/gossip-run.sh")
    "gossip.service"   = file("${path.module}/files/gossip.service")
    "gossip-deploy.sh" = file("${path.module}/files/gossip-deploy.sh")
  }
}

resource "aws_ssm_document" "deploy" {
  count = var.image == null ? 0 : 1

  name            = "${local.name}-deploy"
  document_type   = "Command"
  document_format = "JSON"
  target_type     = "/AWS::EC2::Instance"

  # Files travel as base64: SSM would read {{ }} in them as its own parameters.
  content = jsonencode({
    schemaVersion = "2.2"
    description   = "Deploy GosSIP ${var.image.version} (${var.environment})"
    mainSteps = [{
      action = "aws:runShellScript"
      name   = "deploy"
      inputs = {
        # Host preparation (10 min), a full drain (12 min), the health check and a rollback.
        timeoutSeconds = "2700"
        runCommand = concat(
          ["set -eu", "d=$(mktemp -d)", "trap 'rm -rf \"$d\"' EXIT"],
          [for name, content in local.deploy_files : "echo ${base64encode(content)} | base64 -d > \"$d/${name}\""],
          ["bash \"$d/gossip-deploy.sh\" \"$d\""],
        )
      }
    }]
  })

  lifecycle {
    precondition {
      condition     = length(setintersection(keys(local.managed_env), keys(var.extra_env))) == 0
      error_message = "extra_env must not set variables this module sets itself: ${join(", ", setintersection(keys(local.managed_env), keys(var.extra_env)))}."
    }
  }
}

resource "aws_ssm_association" "deploy" {
  count = var.image == null ? 0 : 1

  association_name                 = "${local.name}-deploy"
  name                             = aws_ssm_document.deploy[0].name
  document_version                 = aws_ssm_document.deploy[0].latest_version
  wait_for_success_timeout_seconds = 3000

  targets {
    key    = "InstanceIds"
    values = [aws_instance.edge.id]
  }

  depends_on = [
    aws_volume_attachment.data,
    aws_secretsmanager_secret_version.generated,
    aws_s3_bucket_policy.recordings,
    aws_vpc_security_group_ingress_rule.sip_udp,
    aws_vpc_security_group_ingress_rule.sip_tcp,
    aws_vpc_security_group_ingress_rule.rtp,
    aws_vpc_security_group_egress_rule.sip,
    aws_vpc_security_group_egress_rule.rtp,
  ]
}
