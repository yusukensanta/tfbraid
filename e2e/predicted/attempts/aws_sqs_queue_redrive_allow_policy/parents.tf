resource "aws_sqs_queue" "a" { name = "attempt-allow" }
resource "aws_sqs_queue" "dead" { name = "attempt-allow-dead" }
