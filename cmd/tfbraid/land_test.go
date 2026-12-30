package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// A PARTIAL transaction whose change is not merged is refused with exit code
// 3 for both reasons, and each option is the word about one of them. It needs
// no engine: a refused landing settles no outputs, and -skip-outputs neither.
func TestLandOptions(t *testing.T) {
	plainEnvironment(t)
	dir := t.TempDir()
	gitScript(t, dir, "git init -q -b main; echo 0 > a; git add -A; git commit -q -m base; git checkout -q -b pr; echo 1 > a; git commit -q -a -m change; git checkout -q main")
	commit := func(rev string) string {
		out, err := exec.Command("git", "-C", dir, "rev-parse", rev).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	path := filepath.Join(t.TempDir(), "log.db")
	ctx := context.Background()
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.Update(ctx, store, func(reg registry.Registry) (registry.Registry, error) {
		now, opt := time.Now(), registry.DefaultOptions()
		reg, _, err := registry.Reserve(reg, registry.Tx{
			ID: "TX1", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"}, PRRef: "o/r#1", BaseSHA: commit("main"), HeadSHA: commit("pr"),
			Claims: []footprint.Claim{{Key: footprint.Addr("terraform_data.a"), Mode: footprint.Write}},
		}, false, now, opt)
		for _, to := range []registry.Status{registry.Applying, registry.Partial} {
			if err == nil {
				reg, err = registry.Advance(reg, "TX1", 1, to, now, opt)
			}
		}
		return reg, err
	})
	if err == nil {
		// As an attempt leaves it: a journal with nothing of an attempt gets
		// no word of who landed.
		err = store.AppendEvent(ctx, "TX1", coord.Event{At: time.Now(), Type: "journal_begun", IDKey: "epoch", IDValue: "1"})
	}
	if err != nil {
		t.Fatal(err)
	}
	store.Close()

	const partial, unmerged = "**Blocked: PARTIAL_APPLY.**", "**Blocked: NOT_MERGED.**"
	for _, tt := range []struct {
		options []string
		code    int
		want    []string
	}{
		{nil, 3, []string{partial, unmerged}},
		{[]string{"-unfinished"}, 3, []string{unmerged}},
		{[]string{"-unmerged"}, 3, []string{partial}},
		// -checked is no word about either: here the clone can tell.
		{[]string{"-checked"}, 3, []string{partial, unmerged}},
		{[]string{"-checked", "-unfinished"}, 3, []string{unmerged}},
		{[]string{"-checked", "-unfinished", "-unmerged"}, exitError, []string{"-checked and -unmerged are not for the same landing, and nothing was landed"}},
		{[]string{"-unfinished", "-unmerged", "-actor", "agent:lander"}, exitOK, []string{"is `LANDED`", "**Note: PARTIAL_APPLY.**", "**Note: NOT_MERGED.**"}},
	} {
		var stdout bytes.Buffer
		var stderr lockedBuffer
		args := append([]string{"land", "-dir", dir, "-coordinator", "sqlite:" + path, "-pr", "o/r#1", "-skip-outputs"}, tt.options...)
		if code := run(ctx, args, &stdout, &stderr); code != tt.code {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", tt.options, code, tt.code, stdout.String(), stderr.String())
		}
		for _, want := range tt.want {
			// The report, or for an error what is said in its place.
			if said := stdout.String() + stderr.String(); !strings.Contains(said, want) {
				t.Errorf("%v: missing %q in:\n%s", tt.options, want, said)
			}
		}
	}
	// Who ended it is in its journal, once: a landing that was refused left
	// nothing there.
	if store, err = sqlite.Open(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	events, err := store.Events(ctx, "TX1")
	if err != nil || len(events) != 2 || events[1].Type != coord.EventLandRun || events[1].IDKey != coord.EventActor || events[1].IDValue != "agent:lander" {
		t.Errorf("the journal: %+v, %v", events, err)
	}
}
