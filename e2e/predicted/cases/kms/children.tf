resource "aws_kms_alias" "a" {
  name          = "alias/kms-a"
  target_key_id = var.v == "1" ? aws_kms_key.a.key_id : aws_kms_key.primary.key_id
}
resource "aws_kms_grant" "a" {
  key_id            = aws_kms_key.a.key_id
  grantee_principal = aws_iam_role.a.arn
  operations        = ["Decrypt"]
  name              = "kms-a"
}
resource "aws_kms_key_policy" "a" {
  key_id = aws_kms_key.a.key_id
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = [{ Sid = "v${var.v}", Action = "kms:*", Effect = "Allow", Resource = "*", Principal = { AWS = "*" } }]
  })
}
# The other types of keys are keys as well: what belongs to a key can belong
# to one of them.
resource "aws_kms_alias" "external" {
  name          = "alias/kms-external"
  target_key_id = aws_kms_external_key.a.id
}
resource "aws_kms_replica_key" "a" {
  region                  = "eu-west-1"
  primary_key_arn         = aws_kms_key.primary.arn
  description             = "v${var.v}"
  deletion_window_in_days = 7
}
# The same key by its ARN.
resource "aws_kms_grant" "by_arn" {
  key_id            = aws_kms_key.a.arn
  grantee_principal = aws_iam_role.a.arn
  operations        = ["Encrypt"]
  name              = "kms-by-arn"
}
