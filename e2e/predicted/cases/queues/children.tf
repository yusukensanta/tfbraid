resource "aws_sqs_queue_policy" "a" {
  queue_url = aws_sqs_queue.a.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid = "v${var.v}", Effect = "Allow", Action = "sqs:SendMessage", Resource = aws_sqs_queue.a.arn, Principal = "*"
    }]
  })
}
# On a queue of its own: moto forgets the policy of a queue when another
# attribute is set.
resource "aws_sqs_queue_redrive_policy" "a" {
  queue_url = aws_sqs_queue.source.id
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dead.arn
    maxReceiveCount     = 3 + tonumber(var.v)
  })
}
