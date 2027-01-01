package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/azblob/azblobtest"
	"github.com/yusukensanta/tfbraid/internal/coord/gcs/gcstest"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// A file with credentials of a coordinator that the repository has is refused
// with the finding that the settings of AWS have: plan, apply, rollback, and
// reconcile end blocked, and the other commands with the error as before. The
// file is the key, and the message has no name.
func TestCredentialsOfTheRepositoryAreAFinding(t *testing.T) {
	const tx = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	plainEnvironment(t)
	gcstest.NoCredentials(t)
	azblobtest.NoCredentials(t)
	bin, calls := fakeEngines(t)
	repo := gitRepository(t, `
echo .terraform > .gitignore
echo 'resource "terraform_data" "a" {}' > main.tf
mkdir ci home; mkdir home/.azure
echo '{"type": "external_account", "token_url": "http://127.0.0.1:1/HIDDEN"}' > ci/hidden-creds.json
echo HIDDEN > ci/hidden-token
echo '*:*:*:*:HIDDEN' > ci/hidden-pgpass
echo '[AzureCloud]' > home/.azure/hidden-clouds.config
git add -A && git commit -q -m base`)
	// A file of another repository is refused as well, and no key has it.
	other := gitRepository(t, `echo '{}' > hidden-creds.json && git add -A && git commit -q -m other`)
	if err := os.Chmod(filepath.Join(repo, "ci", "hidden-pgpass"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	for name, tt := range map[string]struct {
		coordinator string
		environment map[string]string
		says, key   string
		notWindows  bool // az is found in another way there
	}{
		"Google Cloud": {coordinator: inGCS, says: "the credentials for Google Cloud", key: "cfg:file:ci/hidden-creds.json",
			environment: map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": "ci/hidden-creds.json"}},
		"Google Cloud, a file of another repository": {coordinator: inGCS, says: "the credentials for Google Cloud",
			environment: map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": filepath.Join(other, "hidden-creds.json")}},
		"Azure, a token": {coordinator: inAzure, says: "the credentials for Azure", key: "cfg:file:ci/hidden-token",
			environment: map[string]string{"AZURE_TENANT_ID": "tenant", "AZURE_CLIENT_ID": "client", "AZURE_FEDERATED_TOKEN_FILE": filepath.Join(repo, "ci", "hidden-token")}},
		"Azure, the settings of az": {coordinator: inAzure, says: "the credentials for Azure", key: "cfg:file:home/.azure", notWindows: true,
			environment: map[string]string{"AZURE_TOKEN_CREDENTIALS": "AzureCLICredential", "AZURE_CONFIG_DIR": filepath.Join(repo, "home", ".azure")}},
		"Postgres": {coordinator: "postgres://127.0.0.1:1/tfbraid/prod", says: "the files for Postgres", key: "cfg:file:ci/hidden-pgpass",
			environment: map[string]string{"PGUSER": "role", "PGPASSFILE": "ci/hidden-pgpass"}},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.notWindows && runtime.GOOS == "windows" {
				t.Skip("az is a program of another name here")
			}
			if tt.notWindows {
				// An az outside of the repository, which nothing is to start.
				elsewhere := t.TempDir()
				if err := os.WriteFile(filepath.Join(elsewhere, "az"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", elsewhere+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			for name, value := range tt.environment {
				t.Setenv(name, value)
			}
			where := []string{"-dir", repo, "-coordinator", tt.coordinator}
			with := func(args ...string) []string { return append(args, where...) }
			engine := []string{"-engine", filepath.Join(bin, "tofu")}
			for _, args := range [][]string{
				append(with("plan", "-base", "main"), engine...), append(with("apply", "-base", "main", "-auto-approve"), engine...),
				append(with("rollback", tx, "-base", "main", "-auto-approve"), engine...), append(with("reconcile", "-base", "main"), engine...),
				with("land", tx, "-base", "main"), with("recover", tx, "-base", "main"), with("status"), with("mode"),
			} {
				f, log := refusal(t, calls, "SETTINGS_IN_REPOSITORY", args...)
				if !strings.Contains(log, tt.says) || !strings.Contains(log, "of the repository, so a change can have altered it") {
					t.Errorf("%s: the log: %s", args[0], log)
				}
				if f.Code == "" {
					if slices.Contains([]string{"plan", "apply", "rollback", "reconcile"}, args[0]) {
						t.Errorf("%s: no finding", args[0])
					}
					continue
				}
				var keys []report.Key
				if tt.key != "" {
					keys = []report.Key{{Key: tt.key, Mode: "r"}}
				}
				if !slices.Equal(f.Keys, keys) || !strings.Contains(f.Message, "credentials of the coordinator") ||
					strings.Contains(strings.ToLower(f.Message), "hidden") || strings.Contains(f.Message, repo) {
					t.Errorf("%s: %+v", args[0], f)
				}
			}
			// show and export print no report of a command.
			for _, args := range [][]string{with("show", tx), with("export")} {
				var out bytes.Buffer
				var errs lockedBuffer
				if code := run(context.Background(), args, &out, &errs); code != exitError || out.Len() > 0 || !strings.Contains(errs.String(), "of the repository, so a change can have altered it") {
					t.Errorf("%s: exit %d\n%s%s", args[0], code, out.String(), errs.String())
				}
			}
		})
	}
}

// With -isolate the refusal is the same: it is of the credentials with which
// tfbraid itself reads the coordinator, and not of the isolation. The login of
// az is left out, which -isolate refuses before it looks at a file.
func TestCredentialsOfTheRepositoryWithIsolate(t *testing.T) {
	plainEnvironment(t)
	needsNamespaces(t)
	gcstest.NoCredentials(t)
	azblobtest.NoCredentials(t)
	bin, calls := fakeEngines(t)
	repo := gitRepository(t, `
echo .terraform > .gitignore
echo 'resource "terraform_data" "a" {}' > main.tf
mkdir ci
echo '{}' > ci/creds.json
echo token > ci/token
echo '*:*:*:*:x' > ci/pgpass
git add -A && git commit -q -m base`)
	if err := os.Chmod(filepath.Join(repo, "ci", "pgpass"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	for name, tt := range map[string]struct {
		coordinator, key string
		environment      map[string]string
	}{
		"Google Cloud": {inGCS, "cfg:file:ci/creds.json", map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": "ci/creds.json"}},
		"Azure": {inAzure, "cfg:file:ci/token", map[string]string{"AZURE_TENANT_ID": "tenant", "AZURE_CLIENT_ID": "client",
			"AZURE_FEDERATED_TOKEN_FILE": filepath.Join(repo, "ci", "token")}},
		"Postgres": {"postgres://127.0.0.1:1/tfbraid/prod", "cfg:file:ci/pgpass", map[string]string{"PGUSER": "role", "PGPASSFILE": "ci/pgpass"}},
	} {
		t.Run(name, func(t *testing.T) {
			for name, value := range tt.environment {
				t.Setenv(name, value)
			}
			f, log := refusal(t, calls, "SETTINGS_IN_REPOSITORY", "plan", "-isolate", "-base", "main",
				"-dir", repo, "-coordinator", tt.coordinator, "-engine", filepath.Join(bin, "tofu"))
			if !slices.Equal(f.Keys, []report.Key{{Key: tt.key, Mode: "r"}}) || !strings.Contains(f.Message, "credentials of the coordinator") {
				t.Errorf("%+v\n%s", f, log)
			}
		})
	}
}
