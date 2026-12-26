resource "aws_lambda_resource_policy" "a" {
  resource_arn = aws_lambda_function.a.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid = "v${var.v}", Effect = "Allow", Action = "lambda:InvokeFunction", Resource = aws_lambda_function.a.arn, Principal = { Service = "s3.amazonaws.com" }
    }]
  })
}
