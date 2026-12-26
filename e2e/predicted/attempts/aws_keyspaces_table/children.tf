resource "aws_keyspaces_table" "a" {
  keyspace_name = "attempt"
  table_name    = "attempt"
  schema_definition {
    column {
      name = "id"
      type = "ascii"
    }
    partition_key { name = "id" }
  }
}
