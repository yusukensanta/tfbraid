package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// A -base of land that is no commit ends with one of two errors, and both say
// where the name was looked for in the same words (DESIGN.md 13.7). In a
// repository, the settings of that commit are read first, and that fails. The
// error of the landing itself is left for a directory that is in no
// repository: no settings are read there, and the landing goes on until it
// needs the commit to record.
func TestLandBaseThatIsNoCommit(t *testing.T) {
	plainEnvironment(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "log.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.Update(ctx, store, func(reg registry.Registry) (registry.Registry, error) {
		now, opt := time.Now(), registry.DefaultOptions()
		reg, _, err := registry.Reserve(reg, registry.Tx{
			ID: "TX1", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"},
			Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.a"), Mode: footprint.Write}},
		}, false, now, opt)
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if err == nil {
				reg, err = registry.Advance(reg, "TX1", 1, to, now, opt)
			}
		}
		return reg, err
	})
	store.Close()
	if err != nil {
		t.Fatal(err)
	}
	repo, none := t.TempDir(), t.TempDir()
	gitScript(t, repo, "git init -q -b main; git commit -q --allow-empty -m base")
	land := func(dir string) string {
		var stdout bytes.Buffer
		var stderr lockedBuffer
		args := []string{"land", "TX1", "-dir", dir, "-coordinator", "sqlite:" + path, "-skip-outputs", "-base", "nowhere"}
		if code := run(ctx, args, &stdout, &stderr); code != exitError {
			t.Fatalf("in %s: exit code %d, want %d\n%s%s", dir, code, exitError, stdout.String(), stderr.String())
		}
		return stderr.String()
	}
	const looked = "It was looked for where git looks for a ref of that name (nowhere, refs/nowhere, refs/tags/nowhere, refs/heads/nowhere, refs/remotes/nowhere, refs/remotes/nowhere/HEAD)"
	if got := land(repo); !strings.Contains(got, `the commit "nowhere", which is not in the repository. `+looked) || strings.Contains(got, "names no commit") {
		t.Errorf("in a repository: %s", got)
	}
	if got := land(none); !strings.Contains(got, `-base "nowhere" names no commit in the repository of `+none) || !strings.Contains(got, looked) {
		t.Errorf("in no repository: %s", got)
	}
	// Neither landed anything.
	if store, err = sqlite.Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reg, _, err := store.Load(ctx)
	if tx, _ := reg.Find("TX1"); err != nil || tx.Status != registry.Committed {
		t.Errorf("%+v, %v", tx, err)
	}
}
