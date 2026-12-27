resource "aws_docdb_cluster_instance" "a" {
  identifier         = "docdb-a-1"
  cluster_identifier = aws_docdb_cluster.a.cluster_identifier
  instance_class     = "db.t3.medium"
  apply_immediately  = true
  promotion_tier     = tonumber(var.v)
}
resource "aws_neptune_cluster_instance" "a" {
  identifier         = "neptune-a-1"
  cluster_identifier = aws_neptune_cluster.a.cluster_identifier
  instance_class     = "db.t3.medium"
  apply_immediately  = true
  promotion_tier     = tonumber(var.v)
}
