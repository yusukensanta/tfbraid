resource "aws_route53_query_log" "a" {
  zone_id                  = aws_route53_zone.a.zone_id
  cloudwatch_log_group_arn = aws_cloudwatch_log_group.a.arn
}
