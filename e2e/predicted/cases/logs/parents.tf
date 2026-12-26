resource "aws_cloudwatch_log_group" "a" {
  name              = "logs-a"
  retention_in_days = var.v == "1" ? 7 : 14
  tags              = { v = var.v }
}
resource "aws_kinesis_stream" "a" {
  name             = "logs-a"
  shard_count      = 1
  retention_period = 24 + tonumber(var.v)
}
resource "aws_iam_role" "a" {
  name = "logs-a"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "logs.amazonaws.com" } }]
  })
}
