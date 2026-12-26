resource "aws_vpn_gateway_route_propagation" "a" {
  route_table_id = aws_route_table.a.id
  vpn_gateway_id = aws_vpn_gateway.a.id
}
