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
resource "aws_launch_template" "a" {
  name          = "compute-a"
  description   = "v${var.v}"
  image_id      = "ami-12c6146b"
  instance_type = "t3.micro"
}
resource "aws_autoscaling_group" "a" {
  name                = "compute-a"
  min_size            = 0
  max_size            = tonumber(var.v)
  vpc_zone_identifier = [aws_subnet.a.id]
  launch_template {
    id      = aws_launch_template.a.id
    version = "$Latest"
  }
}
resource "aws_key_pair" "a" {
  key_name   = "compute-a"
  public_key = var.public_key
  tags       = { v = var.v }
}
resource "aws_iam_role" "a" {
  name = "compute-a"
  assume_role_policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "eks.amazonaws.com" } }]
  })
}
resource "aws_eks_cluster" "a" {
  name     = "compute-a"
  role_arn = aws_iam_role.a.arn
  vpc_config { subnet_ids = [aws_subnet.a.id, aws_subnet.b.id] }
  tags = { v = var.v }
}
