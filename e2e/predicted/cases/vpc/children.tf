resource "aws_subnet" "child" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.0.2.0/24"
  tags       = { v = var.v }
}
resource "aws_route_table" "child" {
  vpc_id = aws_vpc.a.id
  tags   = { v = var.v }
}
resource "aws_network_acl" "child" {
  vpc_id     = aws_vpc.a.id
  subnet_ids = [aws_subnet.child.id]
  ingress {
    rule_no    = 100
    action     = "allow"
    protocol   = "tcp"
    cidr_block = "10.0.0.0/8"
    from_port  = 80
    to_port    = 80 + tonumber(var.v)
  }
}
resource "aws_egress_only_internet_gateway" "a" {
  vpc_id = aws_vpc.a.id
  tags   = { v = var.v }
}
resource "aws_vpc_endpoint" "child" {
  vpc_id          = aws_vpc.a.id
  service_name    = "com.amazonaws.us-east-1.dynamodb"
  route_table_ids = [aws_route_table.a.id]
  tags            = { v = var.v }
}
resource "aws_vpc_endpoint_route_table_association" "a" {
  route_table_id  = aws_route_table.a.id
  vpc_endpoint_id = aws_vpc_endpoint.a.id
}
resource "aws_vpc_ipv4_cidr_block_association" "a" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.2.0.0/16"
}
resource "aws_vpc_ipv6_cidr_block_association" "a" {
  vpc_id                           = aws_vpc.b.id
  assign_generated_ipv6_cidr_block = true
}
resource "aws_vpc_peering_connection" "a" {
  vpc_id      = aws_vpc.a.id
  peer_vpc_id = aws_vpc.b.id
  auto_accept = true
  tags        = { v = var.v }
}
resource "aws_vpc_dhcp_options_association" "a" {
  vpc_id          = aws_vpc.a.id
  dhcp_options_id = aws_vpc_dhcp_options.a.id
}
resource "aws_main_route_table_association" "a" {
  vpc_id         = aws_vpc.a.id
  route_table_id = var.v == "1" ? aws_route_table.a.id : aws_route_table.b.id
}
resource "aws_route_table_association" "a" {
  subnet_id      = aws_subnet.a.id
  route_table_id = var.v == "1" ? aws_route_table.a.id : aws_route_table.b.id
}
resource "aws_network_acl_rule" "a" {
  network_acl_id = aws_network_acl.a.id
  rule_number    = 100
  protocol       = "tcp"
  rule_action    = "allow"
  cidr_block     = "10.0.0.0/8"
  from_port      = 80
  to_port        = 80 + tonumber(var.v)
}
resource "aws_network_acl_association" "a" {
  network_acl_id = aws_network_acl.a.id
  subnet_id      = aws_subnet.a.id
}
resource "aws_vpc_endpoint_policy" "a" {
  vpc_endpoint_id = aws_vpc_endpoint.a.id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Sid = "v${var.v}", Effect = "Allow", Action = "s3:*", Resource = "*", Principal = "*" }]
  })
}
resource "aws_vpc_endpoint" "interface" {
  vpc_id            = aws_vpc.a.id
  service_name      = "com.amazonaws.us-east-1.ec2"
  vpc_endpoint_type = "Interface"
  subnet_ids        = [aws_subnet.a.id]
}
