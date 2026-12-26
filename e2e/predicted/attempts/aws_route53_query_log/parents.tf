resource "aws_route53_zone" "a" { name = "attempt-log.example.com" }
resource "aws_cloudwatch_log_group" "a" { name = "/aws/route53/attempt-log.example.com" }
