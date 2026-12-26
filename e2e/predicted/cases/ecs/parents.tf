resource "aws_ecs_cluster" "a" {
  name = "ecs-a"
  setting {
    name  = "containerInsights"
    value = var.v == "1" ? "enabled" : "disabled"
  }
}
resource "aws_ecs_task_definition" "a" {
  family       = "ecs-a"
  network_mode = "awsvpc"
  container_definitions = jsonencode([{
    name = "app", image = "app:1", essential = true, memory = 128, cpu = 10
  }])
}
resource "aws_vpc" "a" { cidr_block = "10.0.0.0/16" }
resource "aws_subnet" "a" {
  vpc_id     = aws_vpc.a.id
  cidr_block = "10.0.1.0/24"
}
