resource "aws_fsx_ontap_file_system" "a" {
  deployment_type     = "SINGLE_AZ_1"
  preferred_subnet_id = aws_subnet.a.id
  storage_capacity    = 1024
  subnet_ids          = [aws_subnet.a.id]
  throughput_capacity = 128
}
