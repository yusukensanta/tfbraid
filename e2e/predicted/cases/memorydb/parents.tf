resource "aws_memorydb_cluster" "a" {
  name        = "caches-d"
  acl_name    = "open-access"
  node_type   = "db.t4g.small"
  description = "v${var.v}"
}
