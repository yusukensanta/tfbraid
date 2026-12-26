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
resource "aws_db_subnet_group" "a" {
  name        = "rds-a"
  description = "v${var.v}"
  subnet_ids  = [aws_subnet.a.id, aws_subnet.b.id]
}
resource "aws_db_parameter_group" "a" {
  name   = "rds-a"
  family = "mysql8.0"
  parameter {
    name  = "character_set_server"
    value = var.v == "1" ? "utf8" : "utf8mb4"
  }
}
resource "aws_db_option_group" "a" {
  name                 = "rds-a"
  engine_name          = "mysql"
  major_engine_version = "8.0"
  tags                 = { v = var.v }
}
resource "aws_rds_cluster_parameter_group" "a" {
  name   = "rds-a"
  family = "aurora-mysql8.0"
  parameter {
    name  = "character_set_server"
    value = var.v == "1" ? "utf8" : "utf8mb4"
  }
}
resource "aws_db_instance" "a" {
  identifier          = "rds-a"
  engine              = "mysql"
  engine_version      = "8.0"
  instance_class      = "db.t3.micro"
  allocated_storage   = 10
  username            = "admin"
  password            = var.password
  skip_final_snapshot = true
  apply_immediately   = true
  backup_window       = "0${var.v}:00-0${var.v}:30"
}
