resource "aws_fsx_lustre_file_system" "a" {
  storage_capacity = 1200
  deployment_type  = "SCRATCH_2"
  subnet_ids       = [aws_subnet.a.id]
}
