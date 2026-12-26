resource "aws_elasticache_parameter_group" "a" {
  name   = "caches-a"
  family = "redis7"
}
