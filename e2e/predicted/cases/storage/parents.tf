resource "aws_ebs_volume" "a" {
  availability_zone = "us-east-1a"
  size              = 1
  type              = "gp3"
  tags              = { v = var.v }
}
resource "aws_efs_file_system" "a" {
  creation_token = "storage-a"
  tags           = { v = var.v }
}
resource "aws_backup_vault" "a" {
  name = "storage-a"
  tags = { v = var.v }
}
resource "aws_ecr_repository" "a" {
  name                 = "storage-a"
  image_tag_mutability = var.v == "1" ? "MUTABLE" : "IMMUTABLE"
}
