# ---- Image registry ----------------------------------------------------------------

resource "aws_ecr_repository" "gossip" {
  name                 = local.name
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "gossip" {
  repository = aws_ecr_repository.gossip.name

  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Untagged images after 14 days"
      selection    = { tagStatus = "untagged", countType = "sinceImagePushed", countUnit = "days", countNumber = 14 }
      action       = { type = "expire" }
    }]
  })
}

# ---- Recording spool ---------------------------------------------------------------

# Recordings that are not uploaded yet and the crash-recovery journal. Separate from the
# instance, so a rebuilt host finds them again.
resource "aws_ebs_volume" "data" {
  availability_zone = var.availability_zone
  size              = var.data_volume_gib
  type              = "gp3"
  encrypted         = true

  tags = { Name = "${local.name}-data" }

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_volume_attachment" "data" {
  device_name                    = "/dev/sdf"
  volume_id                      = aws_ebs_volume.data.id
  instance_id                    = aws_instance.edge.id
  stop_instance_before_detaching = true
}

# ---- Recordings --------------------------------------------------------------------

resource "aws_s3_bucket" "recordings" {
  count = length(local.recording_consumers) > 0 ? 1 : 0

  bucket = local.recordings_bucket
}

resource "aws_s3_bucket_public_access_block" "recordings" {
  count = length(aws_s3_bucket.recordings)

  bucket                  = aws_s3_bucket.recordings[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "recordings" {
  count = length(aws_s3_bucket.recordings)

  bucket = aws_s3_bucket.recordings[0].id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "recordings" {
  count = length(aws_s3_bucket.recordings)

  bucket = aws_s3_bucket.recordings[0].id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_policy" "recordings" {
  count = length(aws_s3_bucket.recordings)

  bucket = aws_s3_bucket.recordings[0].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "DenyPlainHttp"
      Effect    = "Deny"
      Principal = "*"
      Action    = "s3:*"
      Resource  = ["arn:aws:s3:::${local.recordings_bucket}", "arn:aws:s3:::${local.recordings_bucket}/*"]
      Condition = { Bool = { "aws:SecureTransport" = "false" } }
    }]
  })

  depends_on = [aws_s3_bucket_public_access_block.recordings]
}

resource "aws_s3_bucket_lifecycle_configuration" "recordings" {
  count = var.recording_retention_days == null ? 0 : length(aws_s3_bucket.recordings)

  bucket = aws_s3_bucket.recordings[0].id

  rule {
    id     = "expire-recordings"
    status = "Enabled"

    filter {}

    expiration {
      days = var.recording_retention_days
    }
  }
}
