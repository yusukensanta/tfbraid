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
resource "aws_acm_certificate" "a" {
  private_key      = var.private_key
  certificate_body = var.certificate
}
resource "aws_alb" "a" {
  name         = "alb-a"
  internal     = true
  subnets      = [aws_subnet.a.id, aws_subnet.b.id]
  idle_timeout = 60 + tonumber(var.v)
  tags         = { v = var.v }
}
resource "aws_alb_target_group" "a" {
  name                 = "alb-a"
  port                 = 80
  protocol             = "HTTP"
  vpc_id               = aws_vpc.a.id
  target_type          = "ip"
  deregistration_delay = 300 + tonumber(var.v)
}
resource "aws_alb_listener" "a" {
  load_balancer_arn = aws_alb.a.arn
  port              = 443
  protocol          = "HTTPS"
  certificate_arn   = aws_acm_certificate.a.arn
  default_action {
    type             = "forward"
    target_group_arn = aws_alb_target_group.a.arn
  }
}
