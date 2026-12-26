resource "aws_rds_cluster" "a" {
  cluster_identifier           = "rds-cluster-a"
  engine                       = "aurora-mysql"
  master_username              = "admin"
  master_password              = var.password
  skip_final_snapshot          = true
  apply_immediately            = true
  preferred_maintenance_window = "sun:0${var.v}:00-sun:0${var.v}:30"
}
