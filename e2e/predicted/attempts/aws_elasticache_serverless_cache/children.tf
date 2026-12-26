resource "aws_elasticache_serverless_cache" "a" {
  name        = "caches-c"
  engine      = "redis"
  description = "v${var.v}"
}
