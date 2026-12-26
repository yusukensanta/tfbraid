resource "aws_s3_bucket" "a" {
  bucket        = "s3-rest-a"
  force_destroy = true
}
resource "aws_s3_bucket" "b" {
  bucket        = "s3-rest-b"
  force_destroy = true
}
resource "aws_s3_bucket_versioning" "b" {
  bucket = aws_s3_bucket.b.id
  versioning_configuration { status = "Enabled" }
}
resource "aws_s3_bucket" "locked" {
  bucket              = "s3-rest-locked"
  object_lock_enabled = true
}
resource "aws_sns_topic" "a" { name = "s3-rest" }
resource "aws_iam_role" "a" {
  name = "s3-rest"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "s3.amazonaws.com" } }]
  })
}
resource "aws_s3_bucket" "abac" { bucket = "s3-rest-abac" }
resource "aws_s3_bucket" "metric" { bucket = "s3-rest-metric" }
resource "aws_s3_bucket" "analytics" { bucket = "s3-rest-analytics" }
