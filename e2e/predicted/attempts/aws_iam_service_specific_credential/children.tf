resource "aws_iam_service_specific_credential" "a" {
  user_name    = aws_iam_user.a.name
  service_name = "codecommit.amazonaws.com"
  status       = var.v == "1" ? "Active" : "Inactive"
}
