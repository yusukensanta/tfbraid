resource "aws_cloudwatch_log_subscription_filter" "a" {
  name            = "logs-a"
  log_group_name  = aws_cloudwatch_log_group.a.name
  filter_pattern  = "v${var.v}"
  destination_arn = aws_kinesis_stream.a.arn
  role_arn        = aws_iam_role.a.arn
}
resource "aws_cloudwatch_log_metric_filter" "a" {
  name           = "logs-a"
  log_group_name = aws_cloudwatch_log_group.a.name
  pattern        = "v${var.v}"
  metric_transformation {
    name      = "errors"
    namespace = "logs"
    value     = "1"
  }
}
resource "aws_cloudwatch_log_stream" "a" {
  name           = "logs-a"
  log_group_name = aws_cloudwatch_log_group.a.name
}
