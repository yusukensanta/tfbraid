resource "aws_sqs_queue_redrive_allow_policy" "a" {
  queue_url = aws_sqs_queue.dead.id
  redrive_allow_policy = jsonencode({
    redrivePermission = "byQueue"
    sourceQueueArns   = [aws_sqs_queue.a.arn]
  })
}
