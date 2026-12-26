resource "aws_kms_replica_external_key" "a" {
  region                  = "eu-west-1"
  primary_key_arn         = aws_kms_external_key.a.arn
  deletion_window_in_days = 7
}
