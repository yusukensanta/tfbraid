resource "aws_kms_external_key" "a" {
  multi_region            = true
  deletion_window_in_days = 7
}
