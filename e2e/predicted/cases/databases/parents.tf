resource "aws_dynamodb_table" "a" {
  name         = "databases-a"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"
  attribute {
    name = "id"
    type = "S"
  }
  deletion_protection_enabled = false
  tags                        = { v = var.v }
}
resource "aws_docdb_cluster" "a" {
  cluster_identifier           = "docdb-a"
  master_username              = "admin1"
  master_password              = var.password
  skip_final_snapshot          = true
  apply_immediately            = true
  preferred_maintenance_window = "sun:0${var.v}:00-sun:0${var.v}:30"
}
resource "aws_neptune_cluster" "a" {
  cluster_identifier           = "neptune-a"
  skip_final_snapshot          = true
  apply_immediately            = true
  preferred_maintenance_window = "sun:0${var.v}:00-sun:0${var.v}:30"
}
