resource "aws_route53_zone" "a" {
  name    = "a.example.com"
  comment = "v${var.v}"
}
resource "aws_cloudwatch_log_group" "a" { name = "/aws/route53/a.example.com" }
resource "aws_kms_key" "a" {
  customer_master_key_spec = "ECC_NIST_P256"
  key_usage                = "SIGN_VERIFY"
  deletion_window_in_days  = 7
}
resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
