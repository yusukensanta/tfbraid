resource "aws_internet_gateway" "child" {
  vpc_id = aws_vpc.c.id
  tags   = { v = var.v }
}
resource "aws_vpn_gateway" "child" {
  vpc_id = aws_vpc.c.id
  tags   = { v = var.v }
}
resource "aws_internet_gateway_attachment" "a" {
  internet_gateway_id = aws_internet_gateway.loose.id
  vpc_id              = aws_vpc.b.id
}
resource "aws_vpn_gateway_attachment" "a" {
  vpn_gateway_id = aws_vpn_gateway.loose.id
  vpc_id         = aws_vpc.b.id
}
resource "aws_route" "a" {
  route_table_id         = aws_route_table.a.id
  destination_cidr_block = "192.0.2.0/24"
  gateway_id             = var.v == "1" ? aws_internet_gateway.a.id : aws_vpn_gateway.a.id
}
# A gateway has a route table as a subnet has one.
resource "aws_route_table_association" "gateway" {
  gateway_id     = aws_internet_gateway.a.id
  route_table_id = aws_route_table.a.id
}
resource "aws_route_table_association" "vpn" {
  gateway_id     = aws_vpn_gateway.a.id
  route_table_id = aws_route_table.b.id
}
resource "aws_route" "ipv6" {
  route_table_id              = aws_route_table.a.id
  destination_ipv6_cidr_block = "2001:db8::/32"
  gateway_id                  = aws_internet_gateway.a.id
}
resource "aws_route" "list" {
  route_table_id             = aws_route_table.a.id
  destination_prefix_list_id = aws_ec2_managed_prefix_list.a.id
  gateway_id                 = aws_internet_gateway.a.id
}
