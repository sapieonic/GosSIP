# What the host may do. It holds no AWS keys: credentials come from this role through IMDSv2.

resource "aws_iam_role" "edge" {
  name        = "${local.name}-edge"
  description = "GosSIP edge host (${var.environment})"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "ec2.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_instance_profile" "edge" {
  name = "${local.name}-edge"
  role = aws_iam_role.edge.name
}

# Session Manager (shell access without SSH) and Run Command (deploys).
resource "aws_iam_role_policy_attachment" "ssm" {
  role       = aws_iam_role.edge.name
  policy_arn = "arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore"
}

resource "aws_iam_role_policy" "edge" {
  name = "edge"
  role = aws_iam_role.edge.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat(
      [
        {
          Sid      = "RegistryLogin"
          Effect   = "Allow"
          Action   = "ecr:GetAuthorizationToken"
          Resource = "*"
        },
        {
          Sid      = "PullImage"
          Effect   = "Allow"
          Action   = ["ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"]
          Resource = aws_ecr_repository.gossip.arn
        },
        {
          Sid      = "ReadOwnSecrets"
          Effect   = "Allow"
          Action   = "secretsmanager:GetSecretValue"
          Resource = values(local.secret_arns)
        },
        {
          # AmazonSSMManagedInstanceCore also lets the host read every parameter in the account.
          Sid      = "NoParameterStore"
          Effect   = "Deny"
          Action   = ["ssm:GetParameter", "ssm:GetParameters", "ssm:GetParametersByPath"]
          Resource = "*"
        },
      ],
      length(local.recording_consumers) == 0 ? [] : [
        {
          # GetObject is for the presigned download links given to consumers.
          Sid       = "Recordings"
          Effect    = "Allow"
          Action    = ["s3:PutObject", "s3:GetObject"]
          Resource  = [for id in sort(local.recording_consumers) : "arn:aws:s3:::${local.recordings_bucket}/${id}/*"]
          Condition = { StringEquals = { "s3:ResourceAccount" = [var.aws_account_id] } }
        },
      ],
    )
  })
}
