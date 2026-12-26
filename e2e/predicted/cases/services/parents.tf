resource "aws_iam_role" "a" {
  name = "services-a"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "states.amazonaws.com" } }]
  })
}
resource "aws_secretsmanager_secret" "a" {
  name                    = "services-a"
  description             = "v${var.v}"
  recovery_window_in_days = 0
}
resource "aws_cognito_user_pool" "a" {
  name                     = "services-a"
  auto_verified_attributes = var.v == "1" ? [] : ["email"]
}
resource "aws_organizations_organization" "a" {}
resource "aws_organizations_account" "a" {
  name       = "services-a"
  email      = "services-a@example.invalid"
  tags       = { v = var.v }
  depends_on = [aws_organizations_organization.a]
}
resource "aws_cloudformation_stack" "a" {
  name = "services-a"
  template_body = jsonencode({
    Resources = { a = { Type = "AWS::SNS::Topic", Properties = { TopicName = "stack-${var.v}" } } }
  })
}
resource "aws_cloudwatch_metric_alarm" "a" {
  alarm_name          = "services-a"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "errors"
  namespace           = "services"
  period              = 60
  statistic           = "Sum"
  threshold           = tonumber(var.v)
}
resource "aws_ssm_parameter" "a" {
  name  = "/services/a"
  type  = "String"
  value = "v${var.v}"
}
resource "aws_mq_broker" "a" {
  broker_name                = "services-a"
  engine_type                = "ActiveMQ"
  engine_version             = "5.18"
  host_instance_type         = "mq.t3.micro"
  apply_immediately          = true
  auto_minor_version_upgrade = true
  tags                       = { v = var.v }
  user {
    username = "services"
    password = var.password
  }
}
