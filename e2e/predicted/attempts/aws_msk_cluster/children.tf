resource "aws_msk_cluster" "a" {
  cluster_name           = "attempt"
  kafka_version          = "3.6.0"
  number_of_broker_nodes = 1
  broker_node_group_info {
    client_subnets  = [aws_subnet.a.id]
    instance_type   = "kafka.t3.small"
    security_groups = [aws_security_group.a.id]
  }
}
