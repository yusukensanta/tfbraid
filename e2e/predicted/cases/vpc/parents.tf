resource "aws_vpc" "a" {
  cidr_block           = "10.0.0.0/16"
  enable_dns_hostnames = var.v == "2"
  tags                 = { v = var.v }
}
resource "aws_vpc" "b" { cidr_block = "10.1.0.0/16" }
resource "aws_vpc_dhcp_options" "a" { domain_name = "vpc.example.com" }
resource "aws_subnet" "a" {
  vpc_id                  = aws_vpc.a.id
  cidr_block              = "10.0.1.0/24"
  map_public_ip_on_launch = var.v == "2"
}
resource "aws_route_table" "a" { vpc_id = aws_vpc.a.id }
resource "aws_route_table" "b" { vpc_id = aws_vpc.a.id }
resource "aws_network_acl" "a" {
  vpc_id = aws_vpc.a.id
  subnet_ids = [aws_subnet.spare.id]
}
# Of no subnet: its creation must not take the whole state.
resource "aws_network_acl" "loose" { vpc_id = aws_vpc.a.id }
resource "aws_subnet" "spare" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.0.9.0/24"
}
resource "aws_vpc_endpoint" "a" {
  vpc_id       = aws_vpc.a.id
  service_name = "com.amazonaws.us-east-1.s3"
}
