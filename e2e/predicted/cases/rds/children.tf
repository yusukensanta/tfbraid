resource "aws_db_snapshot" "a" {
  db_instance_identifier = aws_db_instance.a.identifier
  db_snapshot_identifier = "rds-a"
  tags                   = { v = var.v }
}
