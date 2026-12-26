resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_vpc" "b" { cidr_block = "10.1.0.0/16" }
resource "aws_route53_zone" "a" {
  name = "attempt-authorization.example.com"
  vpc { vpc_id = aws_vpc.a.id }
  lifecycle { ignore_changes = [vpc] }
}
