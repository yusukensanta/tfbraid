resource "aws_secretsmanager_secret_rotation" "a" {
  secret_id           = aws_secretsmanager_secret.a.name # and not its ARN
  rotation_lambda_arn = aws_lambda_function.a.arn
  rotate_immediately  = false
  rotation_rules { automatically_after_days = 30 + tonumber(var.v) }
}
