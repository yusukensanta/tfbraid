resource "aws_fsx_ontap_volume" "a" {
  name                       = "attempt"
  junction_path              = "/attempt"
  size_in_megabytes          = 1024
  storage_virtual_machine_id = "svm-12345678abcdef012"
}
