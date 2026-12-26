resource "aws_route53_key_signing_key" "a" {
  hosted_zone_id             = aws_route53_zone.a.zone_id
  key_management_service_arn = aws_kms_key.a.arn
  name                       = "attempt"
}
