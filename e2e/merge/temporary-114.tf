# Temporary (issue 114), never for main: a plan that fails.
resource "terraform_data" "fails" {
  input = "1"
  lifecycle {
    precondition {
      condition     = terraform.workspace == "none"
      error_message = "This plan is meant to fail."
    }
  }
}
