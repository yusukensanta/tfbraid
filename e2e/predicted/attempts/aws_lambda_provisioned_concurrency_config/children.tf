resource "aws_lambda_provisioned_concurrency_config" "a" {
  function_name                     = aws_lambda_function.a.function_name
  qualifier                         = aws_lambda_function.a.version
  provisioned_concurrent_executions = tonumber(var.v)
}
