resource "aws_fsx_windows_file_system" "a" {
  active_directory_id = "d-1234567890"
  storage_capacity    = 32
  subnet_ids          = [aws_subnet.a.id]
  throughput_capacity = 32
}
