# Amazon Linux 2023: SSM agent, AWS CLI and chrony on Amazon Time Sync are already in it.
data "aws_ssm_parameter" "ami" {
  name = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
}

# One instance, on purpose: the edge keeps its state in memory and SIP is not load-balanced
# (ADR 0013). Do not put it in an auto-scaling group.
resource "aws_instance" "edge" {
  ami                     = nonsensitive(data.aws_ssm_parameter.ami.value)
  instance_type           = var.instance_type
  iam_instance_profile    = aws_iam_instance_profile.edge.name
  disable_api_termination = var.termination_protection

  primary_network_interface {
    network_interface_id = aws_network_interface.edge.id
  }

  # A t3 that has used up its CPU credits would be slowed down and break up the audio. Unlimited
  # charges for the extra CPU instead.
  dynamic "credit_specification" {
    for_each = startswith(var.instance_type, "t3") ? [1] : []
    content {
      cpu_credits = "unlimited"
    }
  }

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  root_block_device {
    volume_type = "gp3"
    volume_size = 30
    encrypted   = true
  }

  # Host preparation only. The application is put on the host by deploy.tf.
  user_data = templatefile("${path.module}/files/user-data.sh.tftpl", {
    data_volume_id = aws_ebs_volume.data.id
  })

  tags = { Name = local.name }

  lifecycle {
    # A newer AMI or an edited boot script must not rebuild or stop the host by surprise.
    # Rebuild on purpose: README.md, "Rebuild the host".
    ignore_changes = [ami, user_data]
  }

  # The boot script installs packages, so the way out must exist first.
  depends_on = [
    aws_eip_association.edge,
    aws_route.internet,
    aws_route_table_association.public,
    aws_vpc_security_group_egress_rule.https,
    aws_iam_role_policy.edge,
    aws_iam_role_policy_attachment.ssm,
  ]
}
