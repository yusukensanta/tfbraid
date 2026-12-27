resource "aws_lambda_permission" "a" {
  function_name = aws_lambda_function.a.function_name
  statement_id  = "allow"
  action        = "lambda:InvokeFunction"
  principal     = "s3.amazonaws.com"
  source_arn    = "arn:aws:s3:::lambda-v${var.v}"
}
resource "aws_lambda_alias" "a" {
  function_name    = aws_lambda_function.a.function_name
  name             = "live"
  description      = "v${var.v}"
  function_version = "1"
}
resource "aws_lambda_function_url" "a" {
  function_name      = aws_lambda_function.a.function_name
  authorization_type = var.v == "1" ? "NONE" : "AWS_IAM"
}
resource "aws_lambda_function_event_invoke_config" "a" {
  function_name          = aws_lambda_function.a.function_name
  maximum_retry_attempts = tonumber(var.v)
}
resource "aws_lambda_event_source_mapping" "a" {
  function_name    = aws_lambda_function.a.arn
  event_source_arn = aws_sqs_queue.a.arn
  batch_size       = tonumber(var.v)
}
# The same function by its ARN.
resource "aws_lambda_permission" "by_arn" {
  function_name = aws_lambda_function.a.arn
  statement_id  = "by-arn"
  action        = "lambda:InvokeFunction"
  principal     = "s3.amazonaws.com"
}
