resource "aws_kms_key" "a" {
  description             = "v${var.v}"
  deletion_window_in_days = 7
  enable_key_rotation     = var.v == "2"
  tags                    = { v = var.v }
}
resource "aws_kms_key" "primary" {
  deletion_window_in_days = 7
  multi_region            = true
}
resource "aws_kms_external_key" "a" {
  description             = "v${var.v}"
  deletion_window_in_days = 7
}
resource "aws_iam_role" "a" {
  name = "kms-a"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" } }]
  })
}
