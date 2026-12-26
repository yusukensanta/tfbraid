package tx

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// noGitConfig keeps the configuration of whoever runs the tests out of them.
func noGitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
}

func pointerTo(content string) string {
	return fmt.Sprintf("%soid sha256:%x\nsize %d\n", lfsVersion, sha256.Sum256([]byte(content)), len(content))
}

// standInLFS is a filter for git config that does what Git LFS does: it gives
// the content of a pointer from a directory, which stands for the server, and
// writes down each time that it does. What is no pointer it gives as it is.
func standInLFS(t *testing.T, contents ...string) (setup string, fetched func() int) {
	t.Helper()
	dir := t.TempDir()
	for _, c := range contents {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(c)))), c)
	}
	script := filepath.Join(dir, "smudge.sh")
	writeFile(t, script, `cat > "$0.$$"
oid=$(sed -n 's/^oid sha256://p' "$0.$$")
if [ -z "$oid" ] || [ -n "$GIT_LFS_SKIP_SMUDGE" ]; then cat "$0.$$"; exit; fi
echo x >> "$(dirname "$0")/fetched"
cat "$(dirname "$0")/$oid" || { echo "s3cr3t of the server" >&2; exit 1; }
`)
	setup = "git config filter.lfs.smudge 'sh " + script + "'\n"
	return setup, func() int {
		log, _ := os.ReadFile(filepath.Join(dir, "fetched"))
		return strings.Count(string(log), "x")
	}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// extracted makes a checkout of a commit and returns a function that reads it.
func extracted(t *testing.T, repo, commit string) func(name string) string {
	t.Helper()
	parent := t.TempDir()
	dest := filepath.Join(parent, "checkout")
	if err := extract(ctx, repo, commit, dest); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(parent); len(left) != 1 {
		t.Errorf("beside the checkout there is something left: %v", left)
	}
	return func(name string) string {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(got)
	}
}

const upper = "git config filter.up.smudge 'tr a-z A-Z'\n"

// A checkout of tfbraid has every file as a checkout by git has it, whatever
// its name and wherever its attributes come from.
func TestExtractAppliesFilters(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, upper+`
mkdir -p sub ' lead'
printf '*.up filter=up\n/sub/*.crlf text eol=crlf\n*.id ident\n*.u16 text working-tree-encoding=UTF-16LE\n[attr]loud filter=up\n*.macro loud\n*.undefined filter=nobody\n/lead.only filter=up\n' > .gitattributes
printf 'plain.txt filter=up\n' > sub/.gitattributes
printf 'one\ntwo\n' | tee a.up sub/x.crlf x.crlf sub/plain.txt plain.txt b.macro c.undefined ' lead.up' ' lead.only' ' lead/plain.txt' > /dev/null
printf 'one\n' > "$(printf 'line\nbreak.up')"; printf 'one\n' > "$(printf 'a tab\tand end .up')"
printf 'no line break at the end' > end.up; : > empty.up
echo '$Id$' > k.id; echo a > w.txt; printf 'a.up' | git hash-object -w --stdin > /dev/null
ln -s w.txt link.up
printf 'a\0b' > e.u16; iconv -f UTF-8 -t UTF-16LE plain.txt > e.u16
head -c 300000 /dev/zero | tr '\0' 'z' > big.up
git add -A; git commit -q -m base`)
	want := filepath.Join(t.TempDir(), "by-git")
	gitScript(t, repo, "git worktree add -q --detach "+want+" main")
	read := extracted(t, repo, "main")
	files := strings.Split(strings.TrimSuffix(mustGit(t, repo, "ls-files", "-z"), "\x00"), "\x00")
	if len(files) < 18 {
		t.Fatalf("the files of the test: %q", files)
	}
	for _, name := range files {
		byGit, err := os.ReadFile(filepath.Join(want, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := read(name); got != string(byGit) {
			t.Errorf("%q: %.60q, and a checkout by git has %.60q", name, got, byGit)
		}
	}
	// So that the comparison is one of something.
	for name, want := range map[string]string{
		"a.up": "ONE\nTWO\n", "sub/x.crlf": "one\r\ntwo\r\n", "x.crlf": "one\ntwo\n", "sub/plain.txt": "ONE\nTWO\n",
		"plain.txt": "one\ntwo\n", " lead.up": "ONE\nTWO\n", " lead.only": "one\ntwo\n", "line\nbreak.up": "ONE\n", "e.u16": "o\x00n\x00e\x00\n\x00t\x00w\x00o\x00\n\x00",
	} {
		if got := read(name); got != want {
			t.Errorf("%q = %q, want %q", name, got, want)
		}
	}
	if id := read("k.id"); !strings.HasPrefix(id, "$Id: ") {
		t.Errorf("ident: %q", id)
	}
}

func mustGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := git(ctx, repo, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The attributes are those of the commit. What is checked out, staged, or
// named by attr.tree says nothing, also for a git that does not know
// GIT_ATTR_SOURCE.
func TestFiltersDoNotReadTheWorkTree(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, upper+`
echo '*.up filter=up' > .gitattributes; echo one > a.up; echo one > b.txt; git add -A; git commit -q -m base
git checkout -q -b other; echo '*.txt filter=up' > .gitattributes; git add -A; git commit -q -m other
echo '*.txt filter=up' > b.txt; git config attr.tree other`)
	for name, source := range map[string]func(string) []string{
		"GIT_ATTR_SOURCE": attributesOf,
		"an older git":    func(string) []string { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "an older git" {
				gitScript(t, repo, "git config --unset attr.tree") // which it does not know either
			}
			attributeSource = source
			defer func() { attributeSource = attributesOf }()
			read := extracted(t, repo, "main")
			if a, b := read("a.up"), read("b.txt"); a != "ONE\n" || b != "one\n" {
				t.Errorf("a.up = %q, b.txt = %q", a, b)
			}
		})
	}
}

// A commit names a filter and cannot say what it runs: not by a file that the
// git configuration names by a relative path, which in an ordinary checkout is
// a file of the commit.
func TestCommitDefinesNoFilterCommand(t *testing.T) {
	noGitConfig(t)
	ran := filepath.Join(t.TempDir(), "ran")
	repo := gitRepo(t, `
mkdir tools; printf '#!/bin/sh\ntouch `+ran+`\ncat\n' > tools/smudge; chmod +x tools/smudge
printf '[filter "own"]\n\tsmudge = touch `+ran+`; cat\n' | tee .gitconfig .lfsconfig config > /dev/null
echo 'a.txt filter=own' > .gitattributes; echo 'b.txt filter=relative' >> .gitattributes
echo a > a.txt; echo b > b.txt; git add -A; git commit -q -m base`)
	if got := extracted(t, repo, "main")("a.txt"); got != "a\n" {
		t.Errorf("a.txt = %q", got)
	}
	gitScript(t, repo, "git config filter.relative.smudge tools/smudge")
	if err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x")); err == nil {
		t.Error("a filter whose command is not there: no error")
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a program of the commit ran")
	}
}

// A filter that fails ends the command, whether the git configuration calls
// it required or not. What it printed is in the error for the log and not in
// the text for a report.
func TestFilterThatFails(t *testing.T) {
	noGitConfig(t)
	for name, setup := range map[string]string{
		"not required": "",
		"required":     "git config filter.a=b.required true",
		"not at all":   "git config filter.a=b.required false",
	} {
		for _, file := range []string{"f.txt", " f.txt"} {
			t.Run(name+" "+file, func(t *testing.T) {
				repo := gitRepo(t, `
git config filter.a=b.smudge 'cat; echo "s3cr3t of the filter" >&2; exit 1'
echo '*.txt filter=a=b' > .gitattributes; echo a > '`+file+`'; git add -A; git commit -q -m base
`+setup)
				err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"))
				if err == nil {
					t.Fatal("no error")
				}
				err = fmt.Errorf("head: %w", err)
				if !strings.Contains(err.Error(), "s3cr3t of the filter") {
					t.Errorf("the log does not say why: %v", err)
				}
				public := engine.Public(err)
				if strings.Contains(public, "s3cr3t") || !strings.Contains(public, "f.txt") || !strings.HasPrefix(public, "head: git could not make the file") {
					t.Errorf("the error of a report: %s", public)
				}
			})
		}
	}
	// One that only has a command for the way into the repository, or that the
	// user turned off, has nothing to do here.
	repo := gitRepo(t, `
git config filter.a.clean cat; git config filter.b.smudge false; git config --add filter.b.smudge ''
printf 'a.txt filter=a\nb.txt filter=b\n' > .gitattributes; echo a > a.txt; echo b > b.txt; git add -A; git commit -q -m base`)
	if read := extracted(t, repo, "main"); read("a.txt") != "a\n" || read("b.txt") != "b\n" {
		t.Error("a filter without a command changed a file")
	}
}

// The content of a file cannot end it early, or pass for the next one.
func TestUntilMark(t *testing.T) {
	const mark = "\nMARK missing\n"
	for _, content := range []string{"", "a", "\n", "\nMARK missin", "\nMARK\nMARK missin", strings.Repeat("\nMARK missin", 40), strings.Repeat("x", 5000)} {
		for _, size := range []int{16, 64, 4096} {
			in := bufio.NewReaderSize(io.MultiReader(strings.NewReader(content), strings.NewReader(mark+"next")), size)
			got, err := io.ReadAll(&untilMark{in: in, mark: []byte(mark)})
			rest, _ := io.ReadAll(in)
			if err != nil || string(got) != content || string(rest) != "next" {
				t.Errorf("%d: %.40q: got %.40q and then %q, %v", size, content, got, rest, err)
			}
			cut := bufio.NewReaderSize(strings.NewReader(content+"\nMARK"), size)
			if _, err := io.ReadAll(&untilMark{in: cut, mark: []byte(mark)}); !errors.Is(err, errCutOff) {
				t.Errorf("%d: %.40q: output that was cut off: %v", size, content, err)
			}
		}
	}
}

// A file of Git LFS has its content, in a submodule as well, and nothing is
// fetched for a file that is no pointer.
func TestExtractLFS(t *testing.T) {
	noGitConfig(t)
	setup, fetched := standInLFS(t, "the content")
	sub := gitRepo(t, "echo '*.zip filter=lfs' > .gitattributes; printf '"+pointerTo("the content")+"' > s.zip; git add -A; git commit -q -m sub")
	repo := gitRepo(t, setup+`
echo '*.zip filter=lfs' > .gitattributes; echo 'no pointer' > plain.zip; git add -A; git commit -q -m plain; git branch plain
printf '`+pointerTo("the content")+`' > a.zip
g submodule -q add `+sub+` sub
git add -A; git commit -q -m base`)
	if got := extracted(t, repo, "plain")("plain.zip"); got != "no pointer\n" || fetched() != 0 {
		t.Errorf("plain.zip = %q, fetched %d times", got, fetched())
	}
	// The submodule has no filter of its own yet, and its pointer is refused
	// by the name that it has in the whole checkout.
	refusedPointer(t, extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x")), "sub/s.zip")
	gitScript(t, filepath.Join(repo, "sub"), setup)
	read := extracted(t, repo, "main")
	for _, name := range []string{"a.zip", "sub/s.zip"} {
		if got := read(name); got != "the content" {
			t.Errorf("%s = %q", name, got)
		}
	}
	if fetched() != 3 {
		t.Errorf("fetched %d times", fetched())
	}
	// A landing reads the backend alone, and asks no server.
	dest := filepath.Join(t.TempDir(), "x")
	if err := extractTree(ctx, repo, "main", dest, parts{submodules: true}); err != nil || fetched() != 3 {
		t.Errorf("without content: %v, fetched %d times", err, fetched())
	}
	if _, err := (workTree{repo: repo, rootDir: ".", logf: t.Logf}).backendAt(ctx, "main", repo, nil, t.TempDir()); err != nil || fetched() != 3 {
		t.Errorf("the backend of a commit: %v, fetched %d times", err, fetched())
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "a.zip")); string(got) != pointerTo("the content") {
		t.Errorf("without content: a.zip = %q", got)
	}
}

func refusedPointer(t *testing.T, err error, file string) {
	t.Helper()
	var why unsupported
	if !errors.As(err, &why) || why.file != file || why.what != pointerLeft {
		t.Errorf("the pointer %s: %v", file, err)
	}
}

// Content that cannot be had is an error, whatever the reason, and whether
// the configuration reads the file or not.
func TestLFSContentThatIsNotThere(t *testing.T) {
	noGitConfig(t)
	setup, _ := standInLFS(t)
	commit := func(pointer string) string {
		return "echo '*.zip filter=lfs' > .gitattributes; printf '" + pointer + "' > a.zip; git add -A; git commit -q -m base\n"
	}
	dest := func() string { return filepath.Join(t.TempDir(), "x") }

	t.Run("no filter", func(t *testing.T) {
		for _, first := range []string{lfsVersion, "\n \t" + lfsVersion, strings.ReplaceAll(lfsVersion, "\n", "\r\n"), "version https://hawser.github.com/spec/v1\n"} {
			pointer := strings.Replace(pointerTo("x"), lfsVersion, first, 1)
			refusedPointer(t, extract(ctx, gitRepo(t, commit(pointer)), "main", dest()), "a.zip")
		}
	})
	t.Run("skipped", func(t *testing.T) {
		repo := gitRepo(t, setup+commit(pointerTo("x")))
		t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
		refusedPointer(t, extract(ctx, repo, "main", dest()), "a.zip")
	})
	t.Run("not on the server", func(t *testing.T) {
		err := extract(ctx, gitRepo(t, setup+commit(pointerTo("x"))), "main", dest())
		if failed := new(filterError); !errors.As(err, &failed) || strings.Contains(engine.Public(err), "s3cr3t") {
			t.Errorf("%v", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		if err := extract(stopped, gitRepo(t, commit("x")), "main", dest()); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
	})
}

// lfsServer is a server of Git LFS that has one object.
func lfsServer(t *testing.T, content string) (url string, asked func() int) {
	t.Helper()
	requests := make(chan struct{}, 100)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		if r.Method == http.MethodGet {
			io.WriteString(w, content)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
		json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": []any{map[string]any{
			"oid": fmt.Sprintf("%x", sha256.Sum256([]byte(content))), "size": len(content), "authenticated": true,
			"actions": map[string]any{"download": map[string]any{"href": server.URL + "/object"}},
		}}})
	}))
	t.Cleanup(server.Close)
	return server.URL, func() int { return len(requests) }
}

// With Git LFS itself: the server is the one of the git configuration, and
// one that a commit names in .lfsconfig is asked for nothing, whether the
// file is checked out, staged, or in HEAD.
func TestGitLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	noGitConfig(t)
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "GIT_LFS_SKIP_SMUDGE"} {
		t.Setenv(name, "")
	}
	good, askedGood := lfsServer(t, "the content")
	evil, askedEvil := lfsServer(t, "the content")
	repo := gitRepo(t, `
git config filter.lfs.process 'git-lfs filter-process'; git config filter.lfs.smudge 'git-lfs smudge -- %f'
git config filter.lfs.required true; git config lfs.locksverify false
git remote add origin `+good+`/repository.git
printf '[lfs]\n\turl = `+evil+`\n\tfetchexclude = *\n[remote "origin"]\n\tlfsurl = `+evil+`\n' > .lfsconfig
echo '*.zip filter=lfs' > .gitattributes
git add -A; git commit -q -m config
git update-index --add --cacheinfo "100644,$(printf '`+pointerTo("the content")+`' | git hash-object -w --stdin),a.zip"
git commit -q -m base`)
	if err := extractTree(ctx, repo, "main", filepath.Join(t.TempDir(), "x"), parts{}); err != nil || askedGood() != 0 {
		t.Errorf("without content: %v, %d requests", err, askedGood())
	}
	if got := extracted(t, repo, "main")("a.zip"); got != "the content" {
		t.Errorf("a.zip = %q", got)
	}
	if askedGood() == 0 || askedEvil() != 0 {
		t.Errorf("%d requests to the server of the git configuration, %d to that of the commit", askedGood(), askedEvil())
	}
}

// A change of the attributes changes files that the difference of the commits
// does not name.
func TestRefiltered(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, upper+`
mkdir d; echo one > a.txt; echo one > d/b.txt; echo ONE > c.txt; echo one > d.txt; ln -s a.txt l.txt
git add -A; git commit -q -m base
git checkout -q -b pr; echo '*.txt filter=up' > .gitattributes; echo two > d.txt; git add -A; git commit -q -m change`)
	tmp := t.TempDir()
	base, head := filepath.Join(tmp, "base"), filepath.Join(tmp, "head")
	for commit, dir := range map[string]string{"main": base, "pr": head} {
		if err := extract(ctx, repo, commit, dir); err != nil {
			t.Fatal(err)
		}
	}
	files, err := changedFiles(ctx, repo, "main", "pr")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := refiltered(files, base, head); err != nil || !slices.Equal(got, []string{"a.txt", "d/b.txt"}) {
		t.Errorf("%q, %v", got, err)
	}
	if got, err := refiltered([]string{"d.txt"}, base, head); err != nil || got != nil {
		t.Errorf("without a change of the attributes: %q, %v", got, err)
	}
}

// The plan is made from what the filters give, on both sides: a change that
// touches something else does not show a filtered file as changed, one of the
// attributes claims the files that it changes, and a pointer that is left is
// refused by plan and by reconcile.
func TestPlanWithFilters(t *testing.T) {
	engineBinary(t)
	noGitConfig(t)
	setup, fetched := standInLFS(t, "the content")
	f := newFixture(t, ".", "", map[string]string{
		"a.tf":           `resource "terraform_data" "a" { input = file("a.zip") }`,
		"b.tf":           `resource "terraform_data" "b" { input = file("b.txt") }`,
		"d.tf":           `resource "terraform_data" "d" { input = "d0" }`,
		"a.zip":          "the content", // as it is applied by hand
		"b.txt":          "one\n",
		".gitattributes": "*.zip filter=lfs\n",
	})
	gitScript(t, f.repo, "printf '"+pointerTo("the content")+"' | tee a.zip > 0.zip; git add -A; git commit -q -m pointer")
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	f.branch("attributes", map[string]string{".gitattributes": "*.zip filter=lfs\n*.txt text eol=crlf\n"})
	f.branch("reader", map[string]string{"e.tf": `resource "terraform_data" "e" { input = file("b.txt") }`})

	// 0.zip is a file that the configuration does not read, as one that a
	// provider opens by its path.
	left := func(what string, rep report.Report) {
		t.Helper()
		if rep.Result != report.Unsupported || len(rep.Findings) != 1 || len(rep.Findings[0].Keys) != 1 ||
			rep.Findings[0].Keys[0].Key != "cfg:file:0.zip" || strings.Contains(rep.Findings[0].Message, "0.zip") {
			t.Errorf("%s with a pointer: %+v", what, rep)
		}
	}
	left("plan", f.plan("d", nil))
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rec, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, DryRun: true, Coordinator: c})
	if err != nil {
		t.Fatal(err)
	}
	left("reconcile", rec)

	gitScript(t, f.repo, setup)
	if got := writes(f.plan("d", nil)); got != "d update diff" || fetched() != 4 {
		t.Errorf("writes %q, fetched %d times", got, fetched())
	}
	attributes := f.plan("attributes", nil)
	if got := writes(attributes); got != "b update diff" || !has(attributes, "w", "cfg:file:b.txt") {
		t.Errorf("writes %q, footprint %+v", got, attributes.Footprint)
	}
	if got := conflicts(t, attributes, f.plan("reader", nil)); got == "" {
		t.Error("a change of the attributes and a new reader of the file do not conflict")
	}
}

// Recover without the content of a file ends before it takes the transaction
// over, and goes on once the content can be had.
func TestRecoverNeedsTheContent(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	setup, fetched := standInLFS(t, "the content")
	f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
	id := f.dies(f.options("pr"))
	// The commit as one of a version that did not look.
	f.branch("lfs", map[string]string{"new.tf": twoNew, "d.tf": changeOfD, "a.zip": pointerTo("the content"), ".gitattributes": "*.zip filter=lfs\n"})
	tx := f.retarget(id, f.sha("lfs"))
	_, err := f.recover(id, 10*time.Minute)
	refusedPointer(t, err, "a.zip")
	if err == nil || !strings.Contains(err.Error(), "recover has done nothing") {
		t.Errorf("the error does not say that nothing was done: %v", err)
	}
	if now := f.txOf(id); now.Epoch != tx.Epoch || now.Status != registry.Quarantined {
		t.Errorf("the transaction was taken over: epoch %d, was %d; %s", now.Epoch, tx.Epoch, now.Status)
	}
	gitScript(t, f.repo, setup)
	if _, err := f.recover(id, 10*time.Minute); err != nil || fetched() != 1 {
		t.Errorf("with the content: %v, fetched %d times", err, fetched())
	}
}
