locals {
  trust = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" } }]
  })
  allow = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "s3:ListBucket", Effect = "Allow", Resource = "arn:aws:s3:::iam-${var.v}" }]
  })
}
resource "aws_iam_role" "a" {
  name               = "iam-a"
  description        = "v${var.v}"
  assume_role_policy = local.trust
  tags               = { v = var.v }
}
resource "aws_iam_role" "b" {
  name               = "iam-b"
  assume_role_policy = local.trust
}
resource "aws_iam_user" "a" {
  name = "iam-a"
  path = "/v${var.v}/"
  tags = { v = var.v }
}
resource "aws_iam_group" "a" {
  name = "iam-a"
}
resource "aws_iam_policy" "a" {
  name   = "iam-a"
  policy = local.allow
}
