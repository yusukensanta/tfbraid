resource "aws_s3_bucket_metadata_configuration" "a" {
  bucket = aws_s3_bucket.a.id
  metadata_configuration {
    inventory_table_configuration { configuration_state = "DISABLED" }
    journal_table_configuration {
      record_expiration { expiration = "DISABLED" }
    }
  }
}
