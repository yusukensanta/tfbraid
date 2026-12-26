resource "aws_security_group" "child" {
  name   = "groups-child"
  vpc_id = aws_vpc.a.id
  ingress {
    protocol    = "tcp"
    from_port   = 80
    to_port     = 80 + tonumber(var.v)
    cidr_blocks = ["10.0.0.0/8"]
  }
  tags = { v = var.v }
}
resource "aws_vpc_security_group_ingress_rule" "a" {
  security_group_id = aws_security_group.a.id
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = "10.${var.v}.0.0/16"
}
resource "aws_vpc_security_group_egress_rule" "a" {
  security_group_id = aws_security_group.a.id
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = "10.${var.v}.0.0/16"
}
resource "aws_security_group_rule" "a" {
  security_group_id = aws_security_group.a.id
  type              = "ingress"
  protocol          = "tcp"
  from_port         = 8080
  to_port           = 8080
  cidr_blocks       = ["10.0.0.0/8"]
  description       = "v${var.v}"
}
resource "aws_vpc_security_group_rules_exclusive" "a" {
  security_group_id = aws_security_group.exclusive.id
  ingress_rule_ids  = []
  egress_rule_ids   = []
}
resource "aws_network_interface_sg_attachment" "a" {
  network_interface_id = aws_network_interface.a.id
  security_group_id    = aws_security_group.a.id
}
