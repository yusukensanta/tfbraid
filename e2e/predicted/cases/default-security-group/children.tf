resource "aws_default_security_group" "a" {
  vpc_id = aws_vpc.a.id
  tags   = { v = var.v }
}
