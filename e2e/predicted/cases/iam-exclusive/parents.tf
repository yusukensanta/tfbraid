locals {
  trust = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "sts:AssumeRole", Effect = "Allow", Principal = { Service = "ec2.amazonaws.com" } }]
  })
  allow = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Action = "s3:ListBucket", Effect = "Allow", Resource = "*" }]
  })
}
resource "aws_iam_role" "a" {
  name               = "iamx-a"
  assume_role_policy = local.trust
}
resource "aws_iam_user" "a" { name = "iamx-a" }
resource "aws_iam_group" "a" { name = "iamx-a" }
resource "aws_iam_group" "b" { name = "iamx-b" }
resource "aws_iam_policy" "a" {
  name   = "iamx-a"
  policy = local.allow
}
resource "aws_iam_policy" "c" {
  name   = "iamx-c"
  policy = local.allow
}
# What the exclusive types do not list, so that they have something to remove.
resource "aws_iam_role_policy" "a" {
  name   = "stray"
  role   = aws_iam_role.a.name
  policy = local.allow
}
resource "aws_iam_user_policy" "a" {
  name   = "stray"
  user   = aws_iam_user.a.name
  policy = local.allow
}
resource "aws_iam_group_policy" "a" {
  name   = "stray"
  group  = aws_iam_group.a.name
  policy = local.allow
}
resource "aws_iam_role_policy_attachment" "a" {
  role       = aws_iam_role.a.name
  policy_arn = aws_iam_policy.stray.arn
}
resource "aws_iam_user_policy_attachment" "a" {
  user       = aws_iam_user.a.name
  policy_arn = aws_iam_policy.stray.arn
}
resource "aws_iam_group_policy_attachment" "a" {
  group      = aws_iam_group.a.name
  policy_arn = aws_iam_policy.stray.arn
}
resource "aws_iam_policy" "stray" {
  name   = "iamx-stray"
  policy = local.allow
}
resource "aws_iam_role" "b" {
  name               = "iamx-b"
  assume_role_policy = local.trust
}
resource "aws_iam_user" "b" { name = "iamx-b" }
