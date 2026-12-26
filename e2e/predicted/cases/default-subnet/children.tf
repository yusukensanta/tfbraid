resource "aws_default_subnet" "a" {
  availability_zone = "us-east-1a"
  tags              = { v = var.v }
}
