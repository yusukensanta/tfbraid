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
mkdir sub real && echo '{}' > Case.json
echo '{}' > committed.json && echo '{}' > sub/committed.json && echo x > real/keep
ln -s sub linked && ln -s sub infra && ln -s '`+outside+`/creds.json' link.json
git add -A && git commit -q -m base
echo '{}' > added.json && git add added.json
echo '{}' > case.json && echo '{}' > written.json && echo '{}' > sub/written.json && echo '{}' > '*.json'
ln -s committed.json made.json && ln -s written.json fine.json
# What the system finds at infra/../creds.json is not what stands here.
mkdir -p `+outside+`/deep/er && ln -sfn `+outside+`/deep/er infra && echo '{}' > '`+outside+`/deep/creds.json' && echo '{}' > creds.json
# Links of the job that lead on through one of the repository, or beside it.
ln -s linked/written.json chain.json && ln -s chain.json chain2.json && ln -s `+outside+`/creds.json out.json
ln -s sub ours
echo '{"altered": true}' > committed.json`)
	if err := os.WriteFile(filepath.Join(outside, "creds.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, ok := range map[string]bool{
		"": true, filepath.Join(outside, "creds.json"): true, filepath.Join(outside, "gone.json"): true, filepath.Join(outside, "no/such/dir.json"): true,
		"written.json": true, "sub/written.json": true, "gone.json": true, "*.json": true, "fine.json": true,
		"out.json": true, "ours/written.json": true, "sub/../written.json": true, "./written.json": true, "creds.json": true,
		"infra/../creds.json": false, "infra/../../creds.json": false, "sub/../committed.json": false, "sub/../infra/../creds.json": false,
		"chain.json": false, "chain2.json": false,
		"committed.json": false, "sub/committed.json": false, "added.json": false, "case.json": false,
		"linked/written.json": false, "linked/committed.json": false, "link.json": false, "made.json": false,
	} {
		for _, relative := range []bool{true, false} {
			given := name
			if name != "" && !filepath.IsAbs(name) && !relative {
				given = repo + "/" + name // Join would clean it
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

// A directory with settings of a program: whatever git tracks in it counts, and
// so does a link to it, also where the file that is looked for is not there.
func TestNothingInRepository(t *testing.T) {
	outside := t.TempDir()
	repo := repository(t, `
mkdir -p tracked/deep home/.azure Upper && echo x > tracked/deep/clouds.config && echo x > home/.azure/clouds.config && echo x > Upper/x
ln -s '`+outside+`' alias && ln -s nowhere dangling && ln -s written inside
git add -A && git commit -q -m base
mkdir -p written/deep upper && echo x > written/config && ln -s tracked made && ln -s written fine
mkdir staged && echo x > staged/config && git add staged`)
	if err := os.Mkdir(filepath.Join(outside, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, ok := range map[string]bool{
		"": true, outside: true, filepath.Join(outside, "gone"): true, "written": true, "written/deep": true, "gone": true, "fine": true, "home/../written": true,
		"tracked": false, "tracked/": false, "tracked/deep": false, "home/.azure": false, "home": false, ".": false, "staged": false, "upper": false,
		"alias": false, "alias/sub": false, "alias/gone": false, "dangling": false, "dangling/x": false, "inside": false, "made": false,
	} {
		for _, relative := range []bool{true, false} {
			given := name
			if name != "" && !filepath.IsAbs(name) && !relative {
				given = repo + "/" + name
			}
			t.Chdir(repo)
			if err := NothingInRepository(t.Context(), given); (err == nil) != ok || err != nil && name != "." && strings.Contains(errtext.Public(err), name) {
				t.Errorf("%s: %v", given, err)
			}
		}
	}
}
