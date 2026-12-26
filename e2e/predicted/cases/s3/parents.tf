resource "aws_s3_bucket" "a" {
  bucket        = "s3-a"
  force_destroy = true
  tags          = { v = var.v }
}
resource "aws_s3_bucket" "b" {
  bucket        = "s3-b"
  force_destroy = true
}
resource "aws_s3_object" "source" {
  bucket  = aws_s3_bucket.b.bucket
  key     = "source"
  content = "v${var.v}"
}
resource "aws_s3_bucket" "c" {
  bucket        = "s3-c"
  force_destroy = true
}
