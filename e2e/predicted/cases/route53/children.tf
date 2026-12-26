resource "aws_route53_record" "a" {
  zone_id = aws_route53_zone.a.zone_id
  name    = "www.a.example.com"
  type    = "A"
  ttl     = 300
  records = ["192.0.2.${var.v}"]
}
resource "aws_route53_zone" "private" {
  name = "private.example.com"
  vpc { vpc_id = aws_vpc.a.id }
  # moto does not say which VPCs a zone has.
  lifecycle { ignore_changes = [vpc] }
}
