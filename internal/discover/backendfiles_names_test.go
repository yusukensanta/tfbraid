package discover

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The names of the files that a backend names are returned wherever the
// files are, and whether they are there or not, with what init recorded.
func TestNamesOfFilesThatABackendNames(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("HOME", "/home/u")
	t.Setenv("CONF", "/etc/conf")
	const block = `terraform {
  backend "s3" {
    bucket                   = "b"
    profile                  = "p"
    shared_config_files      = ["/outside/config", "in/config", "~/.aws/other", "$CONF/x"]
    shared_credentials_files = ["../none"]
    custom_ca_bundle         = "/outside/ca.pem"
  }
}
`
	if err := os.WriteFile(filepath.Join(repo, "main.tf"), []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	work := WorkTree{Repo: repo, Recorded: []string{"/recorded/config", "{\"a\":1}"}}
	blocks, err := BackendsIn(repo, ".", false, work)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"$CONF/x", "../none", "/etc/conf/x", "/home/u/.aws/other", "/outside/ca.pem", "/outside/config", "/recorded/config", "in/config", "~/.aws/other"}
	if got := NamesOf(blocks); !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := work.RecordedNames(); !slices.Equal(got, []string{"/recorded/config"}) {
		t.Errorf("recorded: %q", got)
	}
}
