resource "aws_route53_zone" "a" { name = "exclusive.example.com" }
resource "aws_route53_record" "stray" {
  zone_id = aws_route53_zone.a.zone_id
  name    = "stray.exclusive.example.com"
  type    = "A"
  ttl     = 300
  records = ["192.0.2.1"]
}
