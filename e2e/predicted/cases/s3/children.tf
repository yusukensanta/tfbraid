resource "aws_s3_bucket_accelerate_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  status = var.v == "1" ? "Enabled" : "Suspended"
}
resource "aws_s3_bucket_ownership_controls" "a" {
  bucket = aws_s3_bucket.a.id
  rule { object_ownership = var.v == "1" ? "BucketOwnerPreferred" : "ObjectWriter" }
}
resource "aws_s3_bucket_acl" "a" {
  bucket     = aws_s3_bucket.a.id
  acl        = var.v == "1" ? "private" : "log-delivery-write"
  depends_on = [aws_s3_bucket_ownership_controls.a]
}
resource "aws_s3_bucket_cors_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  cors_rule {
    allowed_methods = ["GET"]
    allowed_origins = ["https://v${var.v}.example.com"]
  }
}
# In a bucket of its own and without an update: moto deletes the bucket where
# the call says to delete this configuration.
resource "aws_s3_bucket_intelligent_tiering_configuration" "a" {
  bucket = aws_s3_bucket.c.id
  name   = "tiering"
  tiering {
    access_tier = "ARCHIVE_ACCESS"
    days        = 90
  }
}
resource "aws_s3_bucket_inventory" "a" {
  bucket                   = aws_s3_bucket.a.id
  name                     = "inventory"
  included_object_versions = var.v == "1" ? "All" : "Current"
  schedule { frequency = "Daily" }
  destination {
    bucket {
      format     = "CSV"
      bucket_arn = aws_s3_bucket.b.arn
    }
  }
}
resource "aws_s3_bucket_lifecycle_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  rule {
    id     = "expire"
    status = "Enabled"
    filter {}
    expiration { days = 90 + tonumber(var.v) }
  }
}
resource "aws_s3_bucket_logging" "a" {
  bucket        = aws_s3_bucket.a.id
  target_bucket = aws_s3_bucket.b.id
  target_prefix = "v${var.v}/"
  depends_on    = [aws_s3_bucket_acl.b]
}
resource "aws_s3_bucket_ownership_controls" "b" {
  bucket = aws_s3_bucket.b.id
  rule { object_ownership = "BucketOwnerPreferred" }
}
resource "aws_s3_bucket_acl" "b" {
  bucket     = aws_s3_bucket.b.id
  acl        = "log-delivery-write"
  depends_on = [aws_s3_bucket_ownership_controls.b]
}
