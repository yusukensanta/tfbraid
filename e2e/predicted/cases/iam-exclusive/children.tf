resource "aws_iam_role_policies_exclusive" "a" {
  role_name    = aws_iam_role.a.name
  policy_names = []
}
resource "aws_iam_user_policies_exclusive" "a" {
  user_name    = aws_iam_user.a.name
  policy_names = []
}
resource "aws_iam_group_policies_exclusive" "a" {
  group_name   = aws_iam_group.a.name
  policy_names = []
}
# They attach what is listed and not attached, and detach the rest.
resource "aws_iam_role_policy_attachments_exclusive" "a" {
  role_name   = aws_iam_role.a.name
  policy_arns = var.v == "1" ? [aws_iam_policy.a.arn] : []
}
resource "aws_iam_user_policy_attachments_exclusive" "a" {
  user_name   = aws_iam_user.a.name
  policy_arns = var.v == "1" ? [aws_iam_policy.a.arn] : []
}
resource "aws_iam_group_policy_attachments_exclusive" "a" {
  group_name  = aws_iam_group.a.name
  policy_arns = var.v == "1" ? [aws_iam_policy.a.arn] : []
}
resource "aws_iam_policy_attachment" "a" {
  name       = "iamx"
  policy_arn = aws_iam_policy.c.arn
  roles      = var.v == "1" ? [aws_iam_role.b.name] : []
  users      = [aws_iam_user.b.name]
  groups     = [aws_iam_group.b.name]
}
resource "aws_iam_group_membership" "a" {
  name  = "iamx"
  group = aws_iam_group.b.name
  users = [aws_iam_user.b.name]
}
