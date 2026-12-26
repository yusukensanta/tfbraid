resource "aws_iam_role" "a" {
  name = "lambda-a"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "lambda.amazonaws.com" } }]
  })
}
resource "aws_s3_bucket" "code" {
  bucket        = "lambda-code"
  force_destroy = true
}
resource "aws_s3_object" "code" {
  bucket         = aws_s3_bucket.code.id
  key            = "code.zip"
  content_base64 = var.zip
}
resource "aws_lambda_function" "a" {
  function_name = "lambda-a"
  description   = "v${var.v}"
  role          = aws_iam_role.a.arn
  runtime       = "python3.12"
  handler       = "index.handler"
  s3_bucket     = aws_s3_bucket.code.id
  s3_key        = aws_s3_object.code.key
  publish       = true
}
resource "aws_sqs_queue" "a" { name = "lambda-a" }
