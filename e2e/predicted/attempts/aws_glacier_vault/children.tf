resource "aws_glacier_vault" "a" {
  name = "storage-a"
  tags = { v = var.v }
}
