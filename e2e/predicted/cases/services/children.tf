resource "aws_secretsmanager_secret_version" "a" {
  secret_id     = aws_secretsmanager_secret.a.id
  secret_string = "${var.password}${var.v}"
}
resource "aws_secretsmanager_secret_policy" "a" {
  secret_arn = aws_secretsmanager_secret.a.arn
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Sid = "v${var.v}", Effect = "Allow", Action = "secretsmanager:GetSecretValue", Resource = "*", Principal = { AWS = aws_iam_role.a.arn } }]
  })
}
