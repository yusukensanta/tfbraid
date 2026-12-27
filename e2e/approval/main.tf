# The root module of the trial of an approval on GitHub (README.md). Nothing
# here is real: terraform_data is part of the engine and only has a value. A
# pull request of the trial changes the value.
terraform {
  backend "local" {}
}

resource "terraform_data" "trial" {
  input = "comment-2"
}
