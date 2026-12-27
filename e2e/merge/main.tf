# The root module of the trial of a merge after an apply (README.md). Nothing
# here is real: terraform_data is part of the engine and only has a value. A
# pull request of the trial adds a file with one more.
terraform {
  backend "local" {}
}

resource "terraform_data" "trial" {
  input = "0"
}

output "trial" {
  value = terraform_data.trial.output
}
