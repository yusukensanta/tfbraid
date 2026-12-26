resource "aws_route53_zone" "a" { name = "attempt-key.example.com" }
resource "aws_kms_key" "a" {
  customer_master_key_spec = "ECC_NIST_P256"
  key_usage                = "SIGN_VERIFY"
  deletion_window_in_days  = 7
}
