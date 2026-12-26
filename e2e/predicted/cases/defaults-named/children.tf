resource "aws_default_route_table" "a" {
  default_route_table_id = aws_vpc.a.default_route_table_id
  tags                   = { v = var.v }
}
resource "aws_default_network_acl" "a" {
  default_network_acl_id = aws_vpc.a.default_network_acl_id
  subnet_ids             = [aws_subnet.a.id]
  ingress {
    rule_no    = 100
    action     = "allow"
    protocol   = "tcp"
    cidr_block = "10.0.0.0/8"
    from_port  = 80
    to_port    = 80 + tonumber(var.v)
  }
}
