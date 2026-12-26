resource "aws_fsx_openzfs_file_system" "a" {
  deployment_type     = "SINGLE_AZ_1"
  storage_capacity    = 64
  subnet_ids          = [aws_subnet.a.id]
  throughput_capacity = 64
}
