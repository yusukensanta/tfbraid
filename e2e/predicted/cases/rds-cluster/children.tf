resource "aws_db_cluster_snapshot" "a" {
  db_cluster_identifier          = aws_rds_cluster.a.cluster_identifier
  db_cluster_snapshot_identifier = "rds-cluster-a"
  tags                           = { v = var.v }
}
resource "aws_rds_cluster_instance" "a" {
  identifier         = "rds-cluster-a-1"
  cluster_identifier = aws_rds_cluster.a.cluster_identifier
  engine             = "aurora-mysql"
  instance_class     = "db.t3.medium"
  apply_immediately  = true
  promotion_tier     = tonumber(var.v)
}
