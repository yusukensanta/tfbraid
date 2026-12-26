resource "aws_acm_certificate" "b" {
  private_key      = var.private_key
  certificate_body = var.certificate
}
resource "aws_lb_listener" "child" {
  load_balancer_arn = aws_lb.a.arn
  port              = 8080 + tonumber(var.v)
  protocol          = "HTTP"
  default_action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.a.arn
  }
}
resource "aws_lb_listener_rule" "a" {
  listener_arn = aws_lb_listener.a.arn
  priority     = 10 + tonumber(var.v)
  action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.a.arn
  }
  condition {
    path_pattern { values = ["/v${var.v}"] }
  }
}
resource "aws_lb_listener_certificate" "a" {
  listener_arn    = aws_lb_listener.a.arn
  certificate_arn = aws_acm_certificate.b.arn
}
resource "aws_lb_target_group_attachment" "a" {
  target_group_arn = aws_lb_target_group.a.arn
  target_id        = "10.0.1.10"
  port             = 80
}
resource "aws_lb" "child" {
  name     = "lb-child"
  internal = true
  subnets  = [aws_subnet.a.id, aws_subnet.b.id]
}
