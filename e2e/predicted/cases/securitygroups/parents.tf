resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_subnet" "a" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.0.1.0/24"
}
resource "aws_security_group" "a" {
  name   = "groups-a"
  vpc_id = aws_vpc.a.id
}
resource "aws_security_group" "exclusive" {
  name   = "groups-exclusive"
  vpc_id = aws_vpc.a.id
  # What the exclusive resource does not list, so that it has something to
  # remove.
  ingress {
    protocol    = "tcp"
    from_port   = 22
    to_port     = 22
    cidr_blocks = ["10.0.0.0/8"]
  }
}
resource "aws_network_interface" "a" { subnet_id = aws_subnet.a.id }
