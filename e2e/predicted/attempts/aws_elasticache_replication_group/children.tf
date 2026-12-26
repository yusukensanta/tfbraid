resource "aws_elasticache_replication_group" "a" {
  replication_group_id = "caches-a"
  description          = "v${var.v}"
  node_type            = "cache.t3.micro"
  num_cache_clusters   = 1
  engine               = "redis"
  apply_immediately    = true
}
