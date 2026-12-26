resource "aws_route53_zone_association" "a" {
  zone_id = aws_route53_zone.private.zone_id
  vpc_id  = aws_vpc.b.id
}
