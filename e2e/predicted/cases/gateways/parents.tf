resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_vpc" "b" { cidr_block = "10.1.0.0/16" }
resource "aws_internet_gateway" "a" { vpc_id = aws_vpc.a.id }
resource "aws_vpn_gateway" "a" { vpc_id = aws_vpc.a.id }
resource "aws_internet_gateway" "loose" {}
resource "aws_vpn_gateway" "loose" {}
resource "aws_route_table" "a" { vpc_id = aws_vpc.a.id }
resource "aws_vpc" "c" { cidr_block = "10.2.0.0/16" }
resource "aws_route_table" "b" { vpc_id = aws_vpc.a.id }
resource "aws_ec2_managed_prefix_list" "a" {
  name           = "gateways"
  address_family = "IPv4"
  max_entries    = 1
}
