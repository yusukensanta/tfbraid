resource "aws_sqs_queue" "a" {
  name                       = "queues-a"
  visibility_timeout_seconds = 30 + tonumber(var.v)
  tags                       = { v = var.v }
}
resource "aws_sqs_queue" "dead" { name = "queues-dead" }
resource "aws_sqs_queue" "source" { name = "queues-source" }
