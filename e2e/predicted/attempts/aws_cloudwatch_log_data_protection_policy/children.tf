resource "aws_cloudwatch_log_data_protection_policy" "a" {
  log_group_name = aws_cloudwatch_log_group.a.name
  policy_document = jsonencode({
    Name    = "v${var.v}"
    Version = "2021-06-01"
    Statement = [
      { Sid = "Audit", DataIdentifier = ["arn:aws:dataprotection::aws:data-identifier/EmailAddress"], Operation = { Audit = { FindingsDestination = {} } } },
      { Sid = "Redact", DataIdentifier = ["arn:aws:dataprotection::aws:data-identifier/EmailAddress"], Operation = { Deidentify = { MaskConfig = {} } } },
    ]
  })
}
