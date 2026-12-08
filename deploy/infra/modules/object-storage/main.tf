# A bucket in Hetzner Object Storage (S3 API) with versioning and a lifecycle:
# old versions expire after noncurrent_days, incomplete uploads after 7 days,
# and current objects after expire_days when set. Optional object lock
# (compliance mode) for backup buckets. Credentials come from the
# environment (MINIO_USER / MINIO_PASSWORD, from OpenBao in CI), never from code.
terraform {
  required_version = ">= 1.11"
  required_providers {
    minio = { source = "aminueza/minio", version = "~> 3.48" }
  }
}

variable "name" {
  description = "Bucket name (globally unique at the provider)."
  type        = string
}

variable "noncurrent_days" {
  description = "Days a replaced or deleted object version is kept."
  type        = number
  default     = 90
}

variable "expire_days" {
  description = "Days after which current objects expire; 0 keeps them."
  type        = number
  default     = 0
}

variable "object_lock_days" {
  description = "Default compliance-mode retention in days; 0 disables object lock (it can only be enabled at creation)."
  type        = number
  default     = 0
}

resource "minio_s3_bucket" "this" {
  bucket         = var.name
  acl            = "private"
  object_locking = var.object_lock_days > 0
  force_destroy  = false

  lifecycle {
    prevent_destroy = true
  }
}

resource "minio_s3_bucket_versioning" "this" {
  bucket = minio_s3_bucket.this.bucket
  versioning_configuration {
    status = "Enabled"
  }
}

resource "minio_ilm_policy" "this" {
  bucket = minio_s3_bucket.this.bucket

  rule {
    id         = "versions"
    status     = "Enabled"
    expiration = var.expire_days > 0 ? "${var.expire_days}d" : null
    noncurrent_expiration {
      days = "${var.noncurrent_days}d"
    }
    abort_incomplete_multipart_upload {
      days_after_initiation = "7d"
    }
  }

  depends_on = [minio_s3_bucket_versioning.this]
}

resource "minio_s3_bucket_object_lock_configuration" "this" {
  count               = var.object_lock_days > 0 ? 1 : 0
  bucket              = minio_s3_bucket.this.bucket
  object_lock_enabled = "Enabled"
  rule {
    default_retention {
      mode = "COMPLIANCE"
      days = var.object_lock_days
    }
  }
}

output "bucket" {
  description = "Bucket name."
  value       = minio_s3_bucket.this.bucket
}
