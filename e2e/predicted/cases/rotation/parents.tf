resource "aws_iam_role" "a" {
  name = "rotation"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "lambda.amazonaws.com" } }]
  })
}
resource "aws_s3_bucket" "code" {
  bucket        = "rotation-code"
  force_destroy = true
}
resource "aws_s3_object" "code" {
  bucket         = aws_s3_bucket.code.id
  key            = "code.zip"
  content_base64 = var.zip
}
resource "aws_lambda_function" "a" {
  function_name = "rotation"
  description   = "v${var.v}"
  role          = aws_iam_role.a.arn
  runtime       = "python3.12"
  handler       = "index.handler"
  s3_bucket     = aws_s3_bucket.code.id
  s3_key        = aws_s3_object.code.key
  publish       = true
}
resource "aws_secretsmanager_secret" "a" {
  name                    = "rotation"
  recovery_window_in_days = 0
}
resource "aws_secretsmanager_secret_version" "a" {
  secret_id     = aws_secretsmanager_secret.a.id
  secret_string = var.password
}
