resource "aws_sns_topic_data_protection_policy" "a" {
  arn = aws_sns_topic.a.arn
  policy = jsonencode({
    Name      = "v${var.v}"
    Version   = "2021-06-01"
    Statement = []
  })
}
