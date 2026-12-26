# As a member of a replication group, which moto does not have.
resource "aws_elasticache_cluster" "a" {
  cluster_id           = "attempt"
  replication_group_id = "attempt-group"
}
