package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// A file with credentials can lie in the checkout, where a step of the job
// wrote it. One that is of the repository cannot be told from what a change
// made of it.
func TestNotInRepository(t *testing.T) {
	outside := t.TempDir()
	repo := repository(t, `
mkdir sub real
echo '{}' > committed.json && echo '{}' > sub/committed.json && echo x > real/keep
ln -s sub linked && ln -s '`+outside+`/creds.json' link.json
git add -A && git commit -q -m base
echo '{}' > added.json && git add added.json
echo '{}' > written.json && echo '{}' > sub/written.json && echo '{}' > '*.json'
ln -s committed.json made.json && ln -s written.json fine.json
echo '{"altered": true}' > committed.json`)
	if err := os.WriteFile(filepath.Join(outside, "creds.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, ok := range map[string]bool{
		"": true, filepath.Join(outside, "creds.json"): true, filepath.Join(outside, "gone.json"): true, filepath.Join(outside, "no/such/dir.json"): true,
		"written.json": true, "sub/written.json": true, "gone.json": true, "*.json": true, "fine.json": true,
		"committed.json": false, "sub/committed.json": false, "added.json": false,
		"linked/written.json": false, "linked/committed.json": false, "link.json": false, "made.json": false,
	} {
		for _, relative := range []bool{true, false} {
			given := name
			if name != "" && !filepath.IsAbs(name) && !relative {
				given = filepath.Join(repo, name)
			}
			t.Chdir(repo)
			err := NotInRepository(t.Context(), given)
			if (err == nil) != ok {
				t.Errorf("%s: %v", given, err)
			}
			if err != nil && name != "" && strings.Contains(errtext.Public(err), ".json") {
				t.Errorf("%s: the report: %s", given, errtext.Public(err))
			}
		}
	}
}
