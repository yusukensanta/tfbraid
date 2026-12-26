resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_vpn_gateway" "a" { vpc_id = aws_vpc.a.id }
resource "aws_route_table" "a" { vpc_id = aws_vpc.a.id }
