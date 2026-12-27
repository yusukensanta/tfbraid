resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_subnet" "a" {
  vpc_id            = aws_vpc.a.id
  cidr_block        = "10.0.1.0/24"
  availability_zone = "us-east-1a"
}
resource "aws_subnet" "b" {
  vpc_id            = aws_vpc.a.id
  cidr_block        = "10.0.2.0/24"
  availability_zone = "us-east-1b"
}
resource "aws_docdb_subnet_group" "a" {
  name        = "docdb-a"
  description = "v${var.v}"
  subnet_ids  = [aws_subnet.a.id, aws_subnet.b.id]
}
resource "aws_neptune_subnet_group" "a" {
  name        = "neptune-a"
  description = "v${var.v}"
  subnet_ids  = [aws_subnet.a.id, aws_subnet.b.id]
}
resource "aws_docdb_cluster_parameter_group" "a" {
  name   = "docdb-a"
  family = "docdb5.0"
  parameter {
    name         = "tls"
    value        = var.v == "1" ? "enabled" : "disabled"
    apply_method = "pending-reboot"
  }
}
resource "aws_neptune_cluster_parameter_group" "a" {
  name   = "neptune-a"
  family = "neptune1.3"
  parameter {
    name         = "neptune_enable_audit_log"
    value        = var.v == "1" ? "0" : "1"
    apply_method = "pending-reboot"
  }
}
# A change of a parameter resets the group first, which moto cannot do.
resource "aws_neptune_parameter_group" "a" {
  name   = "neptune-a"
  family = "neptune1.3"
  tags   = { v = var.v }
}
