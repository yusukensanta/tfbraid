resource "aws_ebs_snapshot" "a" {
  volume_id = aws_ebs_volume.a.id
  tags      = { v = var.v }
}
