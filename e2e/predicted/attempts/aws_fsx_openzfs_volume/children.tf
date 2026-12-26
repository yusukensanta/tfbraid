resource "aws_fsx_openzfs_volume" "a" {
  name             = "attempt"
  parent_volume_id = "fsvol-12345678abcdef012"
}
