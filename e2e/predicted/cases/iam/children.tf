resource "aws_iam_instance_profile" "a" {
  name = "iam-a"
  role = var.v == "1" ? aws_iam_role.a.name : aws_iam_role.b.name
}
resource "aws_iam_openid_connect_provider" "a" {
  url            = "https://iam.example.com"
  client_id_list = ["client"]
}
resource "aws_iam_saml_provider" "a" {
  name = "iam-a"
  saml_metadata_document = join("", [
    "<EntityDescriptor xmlns=\"urn:oasis:names:tc:SAML:2.0:metadata\" entityID=\"https://iam.example.com/${var.v}\">",
    join("", [for i in range(30) : "<!-- a document has at least 1000 characters -->"]),
    "</EntityDescriptor>",
  ])
}
resource "aws_iam_server_certificate" "a" {
  name             = "iam-a"
  certificate_body = var.certificate
  private_key      = var.private_key
}
resource "aws_iam_role_policy_attachment" "a" {
  role       = aws_iam_role.a.name
  policy_arn = aws_iam_policy.a.arn
}
resource "aws_iam_user_policy_attachment" "a" {
  user       = aws_iam_user.a.name
  policy_arn = aws_iam_policy.a.arn
}
resource "aws_iam_group_policy_attachment" "a" {
  group      = aws_iam_group.a.name
  policy_arn = aws_iam_policy.a.arn
}
resource "aws_iam_role_policy" "a" {
  name   = "inline"
  role   = aws_iam_role.a.name
  policy = local.allow
}
resource "aws_iam_user_policy" "a" {
  name   = "inline"
  user   = aws_iam_user.a.name
  policy = local.allow
}
resource "aws_iam_group_policy" "a" {
  name   = "inline"
  group  = aws_iam_group.a.name
  policy = local.allow
}
resource "aws_iam_user_group_membership" "a" {
  user   = aws_iam_user.a.name
  groups = [aws_iam_group.a.name]
}
resource "aws_iam_access_key" "a" {
  user   = aws_iam_user.a.name
  status = var.v == "1" ? "Active" : "Inactive"
}
resource "aws_iam_user_login_profile" "a" { user = aws_iam_user.a.name }
resource "aws_iam_user_ssh_key" "a" {
  username   = aws_iam_user.a.name
  encoding   = "SSH"
  public_key = var.public_key
  status     = var.v == "1" ? "Active" : "Inactive"
}
resource "aws_iam_signing_certificate" "a" {
  user_name        = aws_iam_user.a.name
  certificate_body = var.certificate
  status           = var.v == "1" ? "Active" : "Inactive"
}
