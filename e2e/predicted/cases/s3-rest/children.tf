resource "aws_s3_bucket_notification" "a" {
  bucket = aws_s3_bucket.a.id
  topic {
    topic_arn     = aws_sns_topic.a.arn
    events        = ["s3:ObjectCreated:*"]
    filter_prefix = "v${var.v}/"
  }
}
resource "aws_s3_bucket_object_lock_configuration" "a" {
  bucket = aws_s3_bucket.locked.id
  rule {
    default_retention {
      mode = "GOVERNANCE"
      days = tonumber(var.v)
    }
  }
}
resource "aws_s3_bucket_policy" "a" {
  bucket = aws_s3_bucket.a.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid = "v${var.v}", Effect = "Deny", Action = "s3:DeleteBucket", Resource = aws_s3_bucket.a.arn, Principal = "*"
    }]
  })
}
resource "aws_s3_bucket_public_access_block" "a" {
  bucket            = aws_s3_bucket.a.id
  block_public_acls = var.v == "1"
}
resource "aws_s3_bucket_versioning" "a" {
  bucket = aws_s3_bucket.a.id
  versioning_configuration { status = "Enabled" }
}
resource "aws_s3_bucket_replication_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  role   = aws_iam_role.a.arn
  rule {
    id     = "v${var.v}"
    status = "Enabled"
    destination { bucket = aws_s3_bucket.b.arn }
  }
  depends_on = [aws_s3_bucket_versioning.a, aws_s3_bucket_versioning.b]
}
resource "aws_s3_bucket_request_payment_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  payer  = var.v == "1" ? "Requester" : "BucketOwner"
}
resource "aws_s3_bucket_server_side_encryption_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  rule {
    bucket_key_enabled = var.v == "1"
    apply_server_side_encryption_by_default { sse_algorithm = "aws:kms" }
  }
}
resource "aws_s3_bucket_website_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  index_document { suffix = "v${var.v}.html" }
}
resource "aws_s3_object" "a" {
  bucket  = aws_s3_bucket.b.id
  key     = "dir/object"
  content = "v${var.v}"
}
resource "aws_s3_object_copy" "a" {
  bucket            = aws_s3_bucket.b.id
  key               = "dir/copy"
  source            = "${aws_s3_object.a.bucket}/${aws_s3_object.a.key}"
  tagging_directive = "REPLACE"
  tags              = { v = var.v }
}
resource "aws_s3_bucket_object" "a" {
  bucket  = aws_s3_bucket.b.id
  key     = "dir/old"
  content = "v${var.v}"
}
# Each in a bucket of its own: moto takes the call that deletes one of these
# for one that deletes the bucket.
resource "aws_s3_bucket_abac" "a" {
  bucket = aws_s3_bucket.abac.id
  abac_status { status = var.v == "1" ? "Enabled" : "Disabled" }
}
resource "aws_s3_bucket_metric" "a" {
  bucket = aws_s3_bucket.metric.id
  name   = "metric"
  filter { prefix = "v${var.v}/" }
}
resource "aws_s3_bucket_analytics_configuration" "a" {
  bucket = aws_s3_bucket.analytics.id
  name   = "analytics"
  filter { prefix = "v${var.v}/" }
}
