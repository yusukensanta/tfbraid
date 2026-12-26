resource "aws_sns_topic_policy" "a" {
  arn = aws_sns_topic.a.arn
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid = "v${var.v}", Effect = "Allow", Action = "sns:Publish", Resource = aws_sns_topic.a.arn, Principal = "*"
    }]
  })
}
resource "aws_sns_topic_subscription" "a" {
  topic_arn            = aws_sns_topic.a.arn
  protocol             = "sqs"
  endpoint             = aws_sqs_queue.a.arn
  raw_message_delivery = var.v == "2"
}
