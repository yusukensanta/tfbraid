resource "aws_sfn_state_machine" "a" {
  name     = "services-a"
  role_arn = aws_iam_role.a.arn
  definition = jsonencode({
    Comment = "v${var.v}"
    StartAt = "a"
    States  = { a = { Type = "Pass", End = true } }
  })
}
