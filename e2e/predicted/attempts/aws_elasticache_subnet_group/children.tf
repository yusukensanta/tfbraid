resource "aws_elasticache_subnet_group" "a" {
  name       = "attempt"
  subnet_ids = [aws_subnet.a.id]
}
