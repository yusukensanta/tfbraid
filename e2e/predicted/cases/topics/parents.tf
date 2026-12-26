resource "aws_sns_topic" "a" {
  name         = "topics-a"
  display_name = "v${var.v}"
  tags         = { v = var.v }
}
resource "aws_sqs_queue" "a" { name = "topics-a" }
