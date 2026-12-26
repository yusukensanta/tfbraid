resource "aws_redshift_cluster" "a" {
  cluster_identifier  = "attempt"
  node_type           = "ra3.large"
  master_username     = "admin1"
  master_password     = var.password
  skip_final_snapshot = true
}
