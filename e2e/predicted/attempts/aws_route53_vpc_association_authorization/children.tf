resource "aws_route53_vpc_association_authorization" "a" {
  zone_id = aws_route53_zone.a.zone_id
  vpc_id  = aws_vpc.b.id
}
