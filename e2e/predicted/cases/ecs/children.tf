resource "aws_ecs_service" "a" {
  name            = "ecs-a"
  cluster         = aws_ecs_cluster.a.id
  task_definition = aws_ecs_task_definition.a.arn
  desired_count   = tonumber(var.v)
  network_configuration { subnets = [aws_subnet.a.id] }
}
resource "aws_ecs_cluster_capacity_providers" "a" {
  cluster_name       = aws_ecs_cluster.a.name
  capacity_providers = var.v == "1" ? ["FARGATE"] : ["FARGATE", "FARGATE_SPOT"]
}
# The same cluster by its name.
resource "aws_ecs_service" "named" {
  name            = "ecs-named"
  cluster         = aws_ecs_cluster.a.name
  task_definition = aws_ecs_task_definition.a.arn
  desired_count   = tonumber(var.v)
  network_configuration { subnets = [aws_subnet.a.id] }
}
