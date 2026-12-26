resource "aws_qldb_ledger" "a" {
  name                = "attempt"
  permissions_mode    = "STANDARD"
  deletion_protection = false
}
