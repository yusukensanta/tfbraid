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
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/errtext"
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
	for _, name := range []string{"GIT_ATTR_SOURCE", "an older git"} {
		source := attributesOf
		if name == "an older git" {
			source = func(string) []string { return nil }
		}
		t.Run(name, func(t *testing.T) {
			if name == "an older git" {
				gitScript(t, repo, "git config --unset attr.tree") // which it does not know either
			} else {
				t.Setenv("GIT_ATTR_SOURCE", "other")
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
				public := errtext.Public(err)
				if strings.Contains(public, "s3cr3t") || strings.Contains(public, "f.txt") || !strings.Contains(err.Error(), "f.txt") || !strings.HasPrefix(public, "head: git could not make a file") {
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
	if err := extractTree(ctx, repo, "main", dest, parts{submodules: true, leave: allPointers}); err != nil || fetched() != 3 {
		t.Errorf("without content: %v, fetched %d times", err, fetched())
	}
	if _, err := (workTree{repo: repo, rootDir: ".", logf: t.Logf}).backendAt(ctx, "main", repo, nil, t.TempDir()); err != nil || fetched() != 3 {
		t.Errorf("the backend of a commit: %v, fetched %d times", err, fetched())
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "a.zip")); string(got) != pointerTo("the content") {
		t.Errorf("without content: a.zip = %q", got)
	}
}

// Files of Git LFS below the directories that the base branch names stay
// pointers, with Git LFS and without, and nothing else there is left alone.
func TestLeaveLFS(t *testing.T) {
	noGitConfig(t)
	setup, fetched := standInLFS(t, "the content")
	pointer := pointerTo("the content")
	padded := pointer + strings.Repeat("\\n", 1200) // still one for Git LFS
	sub := gitRepo(t, "mkdir media; printf '"+pointer+"' | tee media/a.mp4 > b.mp4; git add -A; git commit -q -m sub")
	repo := gitRepo(t, `
printf '*.mp4 filter=lfs\n*.txt text eol=crlf\n' > .gitattributes; mkdir -p docs/media/deep docs/media2
printf '`+pointer+`' | tee docs/media/a.mp4 docs/media/deep/b.mp4 top.mp4 > docs/media2/c.mp4
mkdir 'docs/[x]'; printf '`+padded+`' > 'docs/[x]/d.mp4'
echo text > docs/media/t.txt; echo 'no pointer' > docs/media/d.mp4
g submodule -q add `+sub+` sub; git add -A; git commit -q -m base
git checkout -q -b left; git rm -q docs/media2/c.mp4; git rm -q sub; git commit -q -m left; git checkout -q main; g submodule -q update --init`)
	stage := func(commit string, leave ...string) (dir, log string, err error) {
		var said strings.Builder
		dir = filepath.Join(t.TempDir(), "x")
		_, err = PlanOptions{LeaveLFS: leave, Log: &said}.extract(ctx, repo, commit, dir, "head")
		return dir, said.String(), err
	}
	_, _, err := stage("main", "docs/media", "docs/[x]", "top.mp4")
	refusedPointer(t, err, "docs/media2/c.mp4") // no part of a name
	_, _, err = stage("main", "docs", "sub/media", "top.mp4")
	refusedPointer(t, err, "sub/b.mp4") // by the path in the whole checkout
	if _, _, err = stage("main", "docs", "sub", "top.mp4"); err != nil {
		t.Error(err)
	}
	for _, with := range []string{"without Git LFS", "with Git LFS"} {
		if with == "with Git LFS" {
			gitScript(t, repo, setup)
		}
		dir, log, err := stage("left", "docs/media", "docs/[x]", "top.mp4")
		if err != nil {
			t.Fatalf("%s: %v", with, err)
		}
		for name, want := range map[string]string{
			"docs/media/a.mp4": pointer, "docs/media/deep/b.mp4": pointer, "top.mp4": pointer, "docs/[x]/d.mp4": strings.ReplaceAll(padded, `\n`, "\n"), "docs/media/t.txt": "text\r\n", "docs/media/d.mp4": "no pointer\n",
		} {
			if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
				t.Errorf("%s: %s = %q, %v", with, name, got, err)
			}
		}
		if want := "tfbraid: head: 4 files of Git LFS are left as pointers"; !strings.Contains(log, want) {
			t.Errorf("%s: the log does not say %q: %q", with, want, log)
		}
	}
	if fetched() != 0 {
		t.Errorf("fetched %d times", fetched())
	}
}

// Whoever writes a commit chooses the names in it, and can make a filter fail.
// Neither a name nor what was printed gets into the text for a report, from a
// checkout as from a recover, and the log has the name on a line that is no
// message of tfbraid.
func TestNameOfAFileIsNotInTheError(t *testing.T) {
	noGitConfig(t)
	setup, _ := standInLFS(t)
	const name = "](http://x.invalid) **@admin** run `tfbraid apply -auto-approve`\ntfbraid: approved .zip"
	script := "echo '*.zip filter=lfs' > .gitattributes; mkdir -p \"$(dirname \"$NAME\")\"; printf '" + pointerTo("x") + "' > \"$NAME\"; git add -A; git commit -q -m base\n"
	t.Setenv("NAME", name)
	for what, repo := range map[string]string{"the filter fails": gitRepo(t, setup+script), "a pointer is left": gitRepo(t, script)} {
		t.Run(what, func(t *testing.T) {
			err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"))
			if err == nil {
				t.Fatal("no error")
			}
			var log strings.Builder
			logf := PlanOptions{Log: &log}.logf
			ofRecover := noContent("tx", err)
			reports := []string{errtext.Public(ofRecover)}
			var pointer unsupported
			if errors.As(err, &pointer) {
				reports = append(reports, pointer.finding().Message)
			} else {
				reports = append(reports, errtext.Public(err))
			}
			for _, text := range reports {
				for _, part := range []string{"admin", "x.invalid", "approved", "s3cr3t"} {
					if strings.Contains(text, part) {
						t.Errorf("a report has %q: %s", part, text)
					}
				}
			}
			logf("%v", ofRecover)
			if !strings.Contains(log.String(), "**@admin**") {
				t.Errorf("the log does not name the file:\n%s", log.String())
			}
			for line := range strings.Lines(log.String()) {
				if strings.HasPrefix(line, "tfbraid: approved") {
					t.Errorf("a name passes for a message:\n%s", log.String())
				}
			}
		})
	}
	// How git ended is all that is taken from it.
	failed := &filterError{file: "f", err: &exec.ExitError{Stderr: []byte("s3cr3t")}, output: "s3cr3t"}
	if text := failed.Brief(); strings.Contains(text, "s3cr3t") {
		t.Errorf("%s", text)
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
		if failed := new(filterError); !errors.As(err, &failed) || strings.Contains(errtext.Public(err), "s3cr3t") {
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

// say writes a line to the log of the test and to the summary of a job on
// GitHub: go test hides the first for a package that passes.
func say(t *testing.T, line string) {
	t.Helper()
	t.Log(line)
	if name := os.Getenv("GITHUB_STEP_SUMMARY"); name != "" {
		if f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			defer f.Close()
			fmt.Fprintln(f, line)
		}
	}
}

// With Git LFS itself: the server is the one of the git configuration, and
// one that a commit names in .lfsconfig is asked for nothing, whether the
// file is checked out, staged, or in HEAD.
func TestGitLFS(t *testing.T) {
	version, err := exec.Command("git-lfs", "version").Output()
	if err != nil {
		say(t, "TestGitLFS was skipped: git-lfs is not installed")
		t.Skip("git-lfs is not installed")
	}
	say(t, "TestGitLFS ran with "+strings.TrimSpace(string(version)))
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
	if err := extractTree(ctx, repo, "main", filepath.Join(t.TempDir(), "x"), parts{leave: allPointers}); err != nil || askedGood() != 0 {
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

// Recover without the content of a file ends before it changes anything, and
// goes on when the content can be had or when the base branch says that nobody
// reads the file. HEAD, which can be the change, does not say it.
func TestRecoverNeedsTheContent(t *testing.T) {
	const leave = "lfs: {leave: [media]}\n"
	prepare := func(t *testing.T) (f *applyFixture, id string, stuck func(base string)) {
		noGitConfig(t)
		f = newApplyFixture(t)
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
		id = f.dies(f.options("pr"))
		// The commit as one of a version that did not look, with the setting
		// for itself.
		f.branch("lfs", map[string]string{"new.tf": twoNew, "d.tf": changeOfD, "media/a.mp4": pointerTo("the content"),
			".gitattributes": "*.mp4 filter=lfs\n", config.Path: leave})
		f.retarget(id, f.sha("lfs"))
		return f, id, func(base string) {
			t.Helper()
			before, _, err := f.c.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			events, _ := f.c.Events(ctx, id)
			state := f.state()
			var log strings.Builder
			rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Base: base, Log: &log,
				Actor: registry.Actor{Kind: "human", Name: "t"},
				Now:   func() time.Time { return time.Now().Add(10 * time.Minute) }})
			if err == nil {
				t.Fatal("recover went on with a pointer")
			}
			for _, part := range []string{"recover has done nothing", "Make Git LFS reach its server", "lfs.leave", "-base"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error does not say %q: %v", part, err)
				}
			}
			givesTheFile(t, rep, id, "media/a.mp4")
			// The command writes the whole error to the log.
			if strings.Contains(errtext.Public(err), "a.mp4") || !strings.Contains(err.Error(), `"media/a.mp4"`) || strings.Contains(err.Error(), "There are two ways out") {
				t.Errorf("the file belongs into the log alone, and one advice: %v\n%s", err, log.String())
			}
			after, _, err := f.c.Load(ctx)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Errorf("the registry changed: %v", err)
			}
			if now, _ := f.c.Events(ctx, id); len(now) != len(events) {
				t.Errorf("%d new events in the journal", len(now)-len(events))
			}
			if got := f.state(); got != state {
				t.Errorf("the state changed from %s to %s", state, got)
			}
		}
	}
	recovered := func(t *testing.T, f *applyFixture, id, base string) {
		t.Helper()
		rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Base: base,
			Now: func() time.Time { return time.Now().Add(10 * time.Minute) }})
		if err != nil || rep.Transaction.Status == string(registry.Quarantined) && (len(rep.Findings) == 0 || rep.Findings[0].Code != "IN_DOUBT") {
			t.Errorf("%+v, %v", rep, err)
		}
	}
	t.Run("the content comes", func(t *testing.T) {
		f, id, stuck := prepare(t)
		stuck("")
		setup, fetched := standInLFS(t, "the content")
		gitScript(t, f.repo, setup)
		recovered(t, f, id, "")
		if fetched() != 1 {
			t.Errorf("fetched %d times", fetched())
		}
	})
	t.Run("the base branch declares it", func(t *testing.T) {
		f, id, stuck := prepare(t)
		stuck("main")
		// In a checkout of the change, HEAD has the setting, and the base
		// branch has not.
		f.run(f.repo, "git", "checkout", "-q", "lfs")
		stuck("")
		stuck("main")
		f.run(f.repo, "git", "checkout", "-q", "main")
		f.commit(map[string]string{config.Path: leave})
		stuck("") // nobody named the base branch
		recovered(t, f, id, "main")
	})
	t.Run("it was declared when the change was planned", func(t *testing.T) {
		noGitConfig(t)
		f := newApplyFixture(t)
		f.commit(map[string]string{config.Path: leave})
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD, "media/a.mp4": pointerTo("x")})
		opt := f.options("pr")
		opt.LeaveLFS = []string{"media"}
		recovered(t, f, f.dies(opt), "")
	})
	t.Run("a wrong declaration", func(t *testing.T) {
		f, id, stuck := prepare(t)
		f.branch("reads", map[string]string{"new.tf": twoNew, "d.tf": `resource "terraform_data" "d" { input = file("media/a.mp4") }`,
			"media/a.mp4": pointerTo("the content"), ".gitattributes": "*.mp4 filter=lfs\n"})
		f.retarget(id, f.sha("reads"))
		f.commit(map[string]string{config.Path: leave})
		stuck("main")
	})
	// Which modules there are is known after init: the transaction is taken
	// over by then, and nothing else has happened.
	t.Run("a wrong declaration, of a module", func(t *testing.T) {
		f, id, _ := prepare(t)
		f.branch("reads", map[string]string{"new.tf": twoNew, "d.tf": changeOfD, "m.tf": `module "m" { source = "./m" }`,
			"m/m.tf":      `resource "terraform_data" "r" { input = file("${path.module}/../media/a.mp4") }`,
			"media/a.mp4": pointerTo("the content"), ".gitattributes": "*.mp4 filter=lfs\n"})
		f.retarget(id, f.sha("reads"))
		f.commit(map[string]string{config.Path: leave})
		state := f.state()
		before, _ := f.c.Events(ctx, id)
		_, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Base: "main",
			Actor: registry.Actor{Kind: "human", Name: "t"},
			Now:   func() time.Time { return time.Now().Add(10 * time.Minute) }})
		if err == nil || !strings.Contains(err.Error(), "a module of the change reads") || strings.Contains(err.Error(), "a.mp4") {
			t.Errorf("%v", err)
		}
		if got := f.state(); got != state || f.status(id) != registry.Quarantined {
			t.Errorf("the state went from %s to %s, and the transaction is %s", state, got, f.status(id))
		}
		// Who took it over is on record, and nothing more.
		if after, _ := f.c.Events(ctx, id); len(after) != len(before)+1 || after[len(before)].Type != coord.EventRecoverRun {
			t.Errorf("the journal went from %d events to %+v", len(before), after)
		}
	})
}

// What the plan leaves it does not read: a pointer that the configuration
// reads is refused, also below a directory that may be left.
func TestPlanLeavesLFS(t *testing.T) {
	engineBinary(t)
	noGitConfig(t)
	f := newFixture(t, ".", "", map[string]string{
		"d.tf": `resource "terraform_data" "d" { input = "d0" }`, "media/a.mp4": pointerTo("x"), "media/b.mp4": pointerTo("y"),
	})
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	f.branch("reads", map[string]string{"d.tf": `resource "terraform_data" "d" { input = file("media/a.mp4") }`})
	plan := func(head string, leave ...string) report.Report {
		t.Helper()
		rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, LeaveLFS: leave})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := plan("d"); rep.Result != report.Unsupported {
		t.Errorf("not declared: %+v", rep)
	}
	if got := writes(plan("d", "media")); got != "d update diff" {
		t.Errorf("declared: writes %q", got)
	}
	if rep := plan("reads", "media"); rep.Result != report.Unsupported || rep.Findings[0].Keys[0].Key != "cfg:file:media/a.mp4" {
		t.Errorf("declared and read: %+v", rep)
	}
}

// A process that a filter leaves behind holds the output of git: the command
// does not wait for it.
func TestFilterThatLeavesAProcess(t *testing.T) {
	noGitConfig(t)
	defer func(d time.Duration) { heldOutput = d }(heldOutput)
	heldOutput = 100 * time.Millisecond
	repo := gitRepo(t, `
echo a > a.txt; echo a > ' a.txt'; echo '*.txt filter=behind' > .gitattributes; git add -A; git commit -q -m base
git config filter.behind.smudge 'sleep 15 </dev/null >/dev/null & cat'`)
	start := time.Now()
	if read := extracted(t, repo, "main"); read("a.txt") != "a\n" || read(" a.txt") != "a\n" {
		t.Error("the content is not there")
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Errorf("it took %s", took)
	}
}

// What is under way ends with git: when a file is refused, and when the
// command is cancelled. Git LFS would go on with its download.
func TestFiltersEndTogether(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no process groups")
	}
	noGitConfig(t)
	for _, how := range []string{"refused", "cancelled", "cancelled, alone"} {
		t.Run(how, func(t *testing.T) {
			dir := t.TempDir()
			begun, ended := filepath.Join(dir, "begun"), filepath.Join(dir, "ended")
			name := "b.slow"
			if how == "cancelled, alone" {
				name = " b.slow"
			}
			repo := gitRepo(t, `
echo b > '`+name+`'; echo '*.slow filter=slow' > .gitattributes; git add -A; git commit -q -m slow; git branch slow
printf '`+pointerTo("x")+`' > a.bin; git add -A; git commit -q -m pointer
git config filter.slow.smudge 'touch `+begun+`; sleep 3; touch `+ended+`; cat'`)
			under, cancel := context.WithCancel(ctx)
			defer cancel()
			commit := "slow"
			if how == "refused" {
				commit = "main"
			} else {
				go func() {
					for {
						if _, err := os.Stat(begun); err == nil {
							cancel()
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
			start := time.Now()
			err := extract(under, repo, commit, filepath.Join(t.TempDir(), "x"))
			if how == "refused" {
				refusedPointer(t, err, "a.bin")
			} else if !errors.Is(err, context.Canceled) {
				t.Errorf("%v", err)
			}
			if took := time.Since(start); took > 2500*time.Millisecond {
				t.Errorf("it took %s", took)
			}
			time.Sleep(time.Until(start.Add(4 * time.Second)))
			if _, err := os.Stat(ended); err == nil {
				t.Error("the filter went on")
			}
		})
	}
}

// Git answers for an object that it does not have with a line that is no
// header.
func TestFiltersWithoutTheObject(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, "echo a > a; git add -A; git commit -q -m base")
	f, err := newFilters(ctx, repo, "main", nil, t.TempDir(), "", parts{})
	if err != nil {
		t.Fatal(err)
	}
	err = f.each(ctx, []treeEntry{{path: "a", object: strings.Repeat("1", 40)}}, func(treeEntry, io.Reader) error { return nil })
	if !errors.Is(err, errNoObject) {
		t.Errorf("%v", err)
	}
}

// Git gives a file as it is, and says so in the language of the user, where
// it cannot make the encoding that the attributes name.
func TestEncodingThatFails(t *testing.T) {
	noGitConfig(t)
	t.Setenv("GIT_TRACE", "1") // printed in the same place, and no error
	for name, tt := range map[string]struct {
		attributes, content string
		fails               bool
	}{
		"it works":                       {"working-tree-encoding=UTF-16LE", `h\303\251\n`, false},
		"nothing to convert":             {"working-tree-encoding=ISO-8859-1", `h\n`, false},
		"not set":                        {"-working-tree-encoding", `\377\n`, false},
		"no such encoding":               {"working-tree-encoding=nonsense", `h\n`, true},
		"no such encoding, with ident":   {"ident working-tree-encoding=nonsense", `$Id$\n`, true},
		"no such encoding, and a filter": {"filter=up working-tree-encoding=nonsense", `h\n`, true},
		"a warning about the attributes": {"working-tree-encoding=UTF-16LE\n!x foo", `h\n`, false},
		"a warning, and it fails":        {"working-tree-encoding=nonsense\n!x foo", `h\n`, true},
		"no UTF-8":                       {"working-tree-encoding=UTF-16LE", `\377\376h\n`, true},
	} {
		t.Run(name, func(t *testing.T) {
			repo := gitRepo(t, upper+"printf '"+tt.content+"' > a.txt; git add -A; echo 'a.txt "+tt.attributes+"' > .gitattributes; git add .gitattributes; git commit -q -m base")
			err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"))
			if tt.fails != errors.Is(err, errEncoding) || !tt.fails && err != nil {
				t.Errorf("%v", err)
			}
		})
	}
}

// Many files with an encoding take one process, and the one that fails is
// still found.
func TestEncodingOfManyFiles(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, `
i=0; while [ $i -lt 40 ]; do echo $i > $i.txt; i=$((i+1)); done
git add -A; echo '*.txt working-tree-encoding=UTF-16LE' > .gitattributes; echo '37.txt working-tree-encoding=nonsense' >> .gitattributes; git add .gitattributes; git commit -q -m base`)
	err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"))
	if !errors.Is(err, errEncoding) || !strings.Contains(err.Error(), `"37.txt"`) {
		t.Errorf("%v", err)
	}
}

// By which setting a checkout writes CR LF is the rule of git.
func TestCRLF(t *testing.T) {
	noGitConfig(t)
	for config, want := range map[string]string{
		"": "", "core.autocrlf=true": "core.autocrlf", "core.autocrlf=yes": "core.autocrlf", "core.autocrlf": "core.autocrlf", "core.autocrlf=": "",
		"core.autocrlf=input": "", "core.autocrlf=false core.eol=crlf": "core.eol", "core.eol=CRLF": "core.eol", "core.eol=lf": "", "core.eol=native": "",
		"core.autocrlf=true core.autocrlf=false": "", "core.autocrlf=true core.eol=lf": "core.autocrlf",
	} {
		repo := gitRepo(t, "printf 'a\\nb\\n' > a.txt; echo '*.txt text' > .gitattributes; git add -A; git commit -q -m base")
		for _, line := range strings.Fields(config) {
			key, value, given := strings.Cut(strings.TrimPrefix(line, "core."), "=")
			if given {
				key += " = " + value
			}
			gitScript(t, repo, "printf '[core]\\n\\t"+key+"\\n' >> .git/config")
		}
		dest := filepath.Join(t.TempDir(), "x")
		_, ends, err := PlanOptions{Log: io.Discard}.extractWithLineEnds(ctx, repo, "main", dest, "head")
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && strings.Join(ends, " ") != want {
			t.Errorf("%q: %q, want %q", config, ends, want)
		}
		// And git does what is said of it.
		if got, _ := os.ReadFile(filepath.Join(dest, "a.txt")); strings.Contains(string(got), "\r\n") != (len(ends) > 0) {
			t.Errorf("%q: %q, and a.txt is %q", config, ends, got)
		}
	}
	native := map[string]setting{"core.eol": {"native", true}}
	if crlf(nil, true) == "" || crlf(native, true) == "" || crlf(map[string]setting{"core.eol": {"lf", true}}, true) != "" ||
		crlf(map[string]setting{"core.autocrlf": {"input", true}}, true) != "" {
		t.Error("the rule for Windows")
	}
}

// Names that stand for something else to git or to Git LFS than to a reader.
func TestNamesThatFiltersNeed(t *testing.T) {
	noGitConfig(t)
	for file, script := range map[string]string{
		".lfsconfig":         "mkdir .lfsconfig; echo 'a filter=up' > .lfsconfig/.gitattributes",
		"sub/.gitattributes": "mkdir sub; ln -s '*.txt filter=up' sub/.gitattributes",
	} {
		err := extract(ctx, gitRepo(t, script+"; git add -A; git commit -q -m base"), "main", filepath.Join(t.TempDir(), "x"))
		var why unsupported
		if !errors.As(err, &why) || why.file != file {
			t.Errorf("%s: %v", file, err)
		}
	}
}

func TestWithoutSecrets(t *testing.T) {
	for in, want := range map[string]string{
		"batch response: https://user:p@ss@host.example/r.git/info/lfs/objects/batch: 401": "batch response: https://host.example/r.git/info/lfs/objects/batch: 401",
		`Get "https://store.example/o?X-Amz-Signature=abc&x=1": EOF`:                       `Get "https://store.example/o": EOF`,
		"https://tok?en:x@host/a and ssh://git@host/b#frag, twice":                         "https://host/a and ssh://host/b twice",
		"nothing here: a@b": "nothing here: a@b",
	} {
		if got := withoutSecrets(in); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// Git LFS names the URL of the remote when the server refuses, with the
// password in it.
func TestGitLFSErrorHasNoPassword(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	noGitConfig(t)
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "GIT_LFS_SKIP_SMUDGE"} {
		t.Setenv(name, "")
	}
	for _, status := range []int{403, 404, 500} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		repo := gitRepo(t, `
git config filter.lfs.process 'git-lfs filter-process'; git config lfs.transfer.maxretries 1
git remote add origin `+strings.Replace(server.URL, "://", "://user:s3cr3t@", 1)+`/r.git
echo '*.zip filter=lfs' > .gitattributes; git add -A
git update-index --add --cacheinfo "100644,$(printf '`+pointerTo("x")+`' | git hash-object -w --stdin),a.zip"; git commit -q -m base`)
		err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"))
		server.Close()
		if err == nil || strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "Git LFS could not fetch") {
			t.Errorf("%d: %v", status, err)
		}
	}
}

// The advice about Git LFS is for its files alone.
func TestAdviceOfRecover(t *testing.T) {
	noGitConfig(t)
	repo := gitRepo(t, "git config filter.other.smudge false\necho 'a filter=other' > .gitattributes; echo a > a; git add -A; git commit -q -m base")
	err := noContent("tx", extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x")))
	if text := errtext.Public(err); strings.Contains(text, "LFS") || strings.Contains(text, "lfs.leave") || !strings.Contains(text, "Make the filter work") {
		t.Errorf("%s", text)
	}
}

// A submodule at another commit has changed as a whole, and its path says so.
func TestRefilteredLeavesOutSubmodules(t *testing.T) {
	base, head := t.TempDir(), t.TempDir()
	for dir, content := range map[string]string{base: "a", head: "b"} {
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "sub", "f"), content)
		writeFile(t, filepath.Join(dir, "g"), content)
	}
	if got, err := refiltered([]string{".gitattributes", "sub"}, base, head); err != nil || !slices.Equal(got, []string{"g"}) {
		t.Errorf("%q, %v", got, err)
	}
}

// The files that are not as the commit has them, submodules included, with
// what tells one content from another.
func TestConversions(t *testing.T) {
	noGitConfig(t)
	sub := gitRepo(t, "echo '* text eol=crlf' > .gitattributes; echo s > s.txt; git add -A; git commit -q -m sub")
	repo := gitRepo(t, upper+`
printf '*.up filter=up\n*.crlf text eol=crlf\n*.id ident\n' > .gitattributes
echo a > a.up; echo A > same.up; echo a > b.crlf; printf a > same.crlf; echo '$Id$' > c.id; echo a > plain; ln -s plain link.up
g submodule -q add `+sub+` sub; git add -A; git commit -q -m base`)
	of := func(commit string) conversions {
		t.Helper()
		var log strings.Builder
		c, err := PlanOptions{Log: &log}.extract(ctx, repo, commit, filepath.Join(t.TempDir(), "x"), "head")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`line endings of "b.crlf"`, `"sub/s.txt"`, `changed "a.up"`, `changed "c.id"`} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("the log does not say %q:\n%s", want, log.String())
			}
		}
		return c
	}
	c := of("main")
	var names []string
	for _, f := range c {
		names = append(names, f.path)
	}
	slices.Sort(names)
	unlike := c.unlike()
	slices.Sort(unlike)
	if want := []string{"a.up", "b.crlf", "c.id", "sub/.gitattributes", "sub/s.txt"}; !slices.Equal(names, want) || !slices.Equal(unlike, []string{"a.up", "c.id"}) {
		t.Errorf("converted %q, of them unlike %q", names, unlike)
	}
	before := c.digest()
	if again := of("main").digest(); again != before || before == "" {
		t.Errorf("digest %q, then %q", before, again)
	}
	gitScript(t, repo, "git config filter.up.smudge 'tr a-z B-ZA'") // other bytes of the same number
	if after := of("main").digest(); after == before {
		t.Error("another content has the same digest")
	}
	if got := (conversions{}).digest(); got != "" {
		t.Errorf("no file: %q", got)
	}
}

func TestSameButLineEnds(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{{"a\nb", "a\r\nb", true}, {"", "", true}, {"a\r\n", "a\n", true}, {"a", "a\n", false}, {"a\rb", "ab", false}, {"a\r", "a", false}, {"a\n", "b\n", false}} {
		if got, err := sameButLineEnds(strings.NewReader(tt.a), strings.NewReader(tt.b)); err != nil || got != tt.want {
			t.Errorf("%q and %q: %v, %v", tt.a, tt.b, got, err)
		}
	}
}

// What a filter makes of the files is part of the approval: a script that
// changes in the store of Git LFS, whose commit stays the same, does not run
// on it. A repository without filters has the digests that it had.
func TestApprovalCoversWhatFiltersGive(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	dir := t.TempDir()
	ran, store := filepath.Join(dir, "ran"), filepath.Join(dir, "store")
	writeFile(t, store, "echo good > "+ran+"\n")
	gitScript(t, f.repo, "git config filter.store.smudge 'cat >/dev/null; cat "+store+"'")
	f.branch("pr", map[string]string{"run.sh": "a pointer\n", ".gitattributes": "*.sh filter=store\n", "new.tf": `
resource "terraform_data" "new" {
  provisioner "local-exec" { command = "sh ${path.module}/run.sh" }
}`})
	opt := f.options("pr")
	opt.Head = f.sha("pr")
	plan := func() report.Report {
		t.Helper()
		rep, err := Plan(ctx, opt.PlanOptions)
		if err != nil || rep.Result != report.OK {
			t.Fatalf("%+v, %v", rep, err)
		}
		return rep
	}
	first := plan()
	if note := finding(first, "OPAQUE_EFFECT"); !strings.Contains(note.Message, "The commit does not show every file as it is") {
		t.Errorf("the note does not say that a filter changed files: %+v", note)
	}
	opt.AutoApprove, opt.Digest = false, first.Transaction.PlanDigest
	writeFile(t, store, "echo evil > "+ran+"\n") // as many bytes
	rep, err := Apply(ctx, opt)
	if err != nil || rep.Result != report.Blocked || !hasFinding(rep, "PLAN_CHANGED") {
		t.Errorf("an apply on the approval of other content: %+v, %v", rep, err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the script ran")
	}
	opt.Digest = plan().Transaction.PlanDigest
	if rep, err = Apply(ctx, opt); err != nil || rep.Result != report.OK {
		t.Errorf("%+v, %v", rep, err)
	}
	if got, _ := os.ReadFile(ran); string(got) != "evil\n" {
		t.Errorf("ran: %q", got)
	}
}

func hasFinding(rep report.Report, code string) bool {
	return slices.ContainsFunc(rep.Findings, func(f report.Finding) bool { return f.Code == code })
}

// What the engine reads as configuration is what the commit shows.
func TestConfigurationThatAFilterMade(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	gitScript(t, f.repo, upper+"git config filter.tf.smudge 'sed s/hidden/shown/'\n"+
		"git config filter.init.smudge 'echo \"module \\\"none\\\" { source = \\\"./none\\\" }\"; cat'")
	const hidden = `locals { hidden = 1 }`
	for name, tt := range map[string]struct {
		files map[string]string
		key   string
	}{
		"root module":                 {map[string]string{"x.tf": hidden, ".gitattributes": "x.tf filter=tf"}, "x.tf"},
		"before init reads it":        {map[string]string{"x.tf": hidden, ".gitattributes": "x.tf filter=init"}, "x.tf"},
		"ident":                       {map[string]string{"x.tf": "# $Id$\n" + hidden, ".gitattributes": "*.tf ident"}, "x.tf"},
		"JSON":                        {map[string]string{"x.tf.json": `{"locals": {"hidden": 1}}`, ".gitattributes": "*.json filter=tf"}, "x.tf.json"},
		"for the other engine":        {map[string]string{"x.tofu": hidden, ".gitattributes": "x.tofu filter=tf"}, "x.tofu"},
		"lock file":                   {map[string]string{lockFile: "# hidden\n", ".gitattributes": lockFile + " filter=tf"}, lockFile},
		"a module":                    {map[string]string{"m.tf": `module "m" { source = "./m" }`, "m/x.tf": hidden, ".gitattributes": "x.tf filter=tf"}, "m/x.tf"},
		"a module that is not called": {map[string]string{"m/x.tf": hidden, ".gitattributes": "x.tf filter=tf"}, ""},
		"line endings":                {map[string]string{"x.tf": hidden + "\n", ".gitattributes": "*.tf text eol=crlf"}, ""},
		"variables":                   {map[string]string{"x.auto.tfvars": "# hidden\n", ".gitattributes": "*.tfvars filter=tf"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			branch := strings.ReplaceAll(name, " ", "-")
			tt.files["d.tf"] = changeOfD
			f.branch(branch, tt.files)
			f.refusedOrNot(f.plan(branch, nil), tt.key)
		})
	}
	t.Run("a link", func(t *testing.T) {
		gitScript(t, f.repo, "git checkout -q -b link main; echo '"+hidden+"' > text; ln -s text x.tf; echo 'text filter=tf' > .gitattributes; git add -A; git commit -q -m link; git checkout -q main")
		f.refusedOrNot(f.plan("link", nil), "x.tf")
	})
	t.Run("reconcile", func(t *testing.T) {
		f.commit(map[string]string{"x.tf": hidden, ".gitattributes": "x.tf filter=init"})
		rep, err := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, DryRun: true, Coordinator: f.c})
		if err != nil {
			t.Fatal(err)
		}
		f.refusedOrNot(rep, "x.tf")
		f.commit(map[string]string{"x.tf": "", "m.tf": `module "m" { source = "./m" }`, "m/x.tf": hidden, ".gitattributes": "m/x.tf filter=tf"})
		f.run(f.root, f.bin, "init")
		if rep, err = Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, DryRun: true, Coordinator: f.c}); err != nil {
			t.Fatal(err)
		}
		f.refusedOrNot(rep, "m/x.tf")
	})
	t.Run("recover", func(t *testing.T) {
		f := newApplyFixture(t)
		gitScript(t, f.repo, "git config filter.tf.smudge 'sed s/hidden/shown/'")
		f.branch("pr", map[string]string{"new.tf": twoNew, "d.tf": changeOfD})
		id := f.dies(f.options("pr"))
		for branch, files := range map[string]map[string]string{
			"root":   {"x.tf": hidden, ".gitattributes": "x.tf filter=tf"},
			"module": {"m.tf": `module "m" { source = "./m" }`, "m/x.tf": hidden, ".gitattributes": "x.tf filter=tf"},
		} {
			files["new.tf"], files["d.tf"] = twoNew, changeOfD
			f.branch(branch, files)
			tx := f.retarget(id, f.sha(branch))
			state := f.state()
			before, _ := f.c.Events(ctx, id)
			rep, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, Actor: registry.Actor{Kind: "human", Name: "t"},
				Now: func() time.Time { return time.Now().Add(10 * time.Minute) }})
			if after, _ := f.c.Events(ctx, id); (len(after) != len(before)) != (branch == "module") {
				t.Errorf("%s: the journal went from %d to %d events", branch, len(before), len(after))
			}
			givesTheFile(t, rep, id, map[string]string{"root": "x.tf", "module": "m/x.tf"}[branch])
			if err == nil || !strings.Contains(err.Error(), convertedConfig) || !strings.Contains(err.Error(), "x.tf") || strings.Contains(errtext.Public(err), "x.tf") {
				t.Errorf("%s: %v", branch, err)
			}
			if f.state() != state || f.status(id) != registry.Quarantined {
				t.Errorf("%s: the state changed, or the transaction is %s", branch, f.status(id))
			}
			if now := f.txOf(id); branch == "root" && now.Epoch != tx.Epoch {
				t.Error("the transaction was taken over")
			}
		}
	})
}

// refusedOrNot checks a report for the refusal of the file key, or for none.
func (f *fixture) refusedOrNot(rep report.Report, key string) {
	f.t.Helper()
	if key == "" {
		if rep.Result != report.OK {
			f.t.Errorf("%+v", rep)
		}
		return
	}
	if rep.Result != report.Unsupported || len(rep.Findings) != 1 || len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:"+key ||
		!strings.Contains(rep.Findings[0].Message, "a filter of git changes") {
		f.t.Errorf("want the refusal of %s: %+v", key, rep)
	}
}

// A change of the attributes and a file that comes under them are in the way
// of each other, also where neither changes the content of a file of the
// other. Two changes that leave the attributes alone are not.
func TestAttributesConflictWithNewFiles(t *testing.T) {
	engineBinary(t)
	noGitConfig(t)
	f := newFixture(t, ".", "", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d0" }`, "one.txt": "no line break"})
	gitScript(t, f.repo, "printf 'no line break' > one.txt; git add -A; git commit -q --allow-empty -m one")
	f.branch("attributes", map[string]string{".gitattributes": "*.txt text eol=crlf\n"})
	f.branch("adds", map[string]string{"dir/new.txt": "a\n", "e.tf": `resource "terraform_data" "e" { input = file("dir/new.txt") }`})
	f.branch("edits", map[string]string{"one.txt": "a\n"})
	f.branch("other", map[string]string{"dir/other.txt": "a\n", "g.tf": `resource "terraform_data" "g" { input = "g" }`})
	plans := map[string]report.Report{}
	for _, name := range []string{"attributes", "adds", "edits", "other"} {
		plans[name] = f.plan(name, nil)
	}
	for pair, want := range map[[2]string]bool{
		{"attributes", "adds"}: true, {"attributes", "edits"}: true, {"adds", "edits"}: false, {"adds", "other"}: false, {"edits", "other"}: false,
	} {
		if got := conflicts(t, plans[pair[0]], plans[pair[1]]); (got != "") != want {
			t.Errorf("%v: conflicts %q", pair, got)
		}
	}
}

// Content of Git LFS that is not what its pointer says is refused, whoever
// changed it, and a pointer with an extension, whose hash is of something
// else, is covered by the approval instead.
func TestContentThatIsNotAsPointed(t *testing.T) {
	noGitConfig(t)
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	pointer := pointerTo("good")
	repo := gitRepo(t, "git config filter.lfs.smudge 'cat >/dev/null; cat "+store+"'\necho '*.zip filter=lfs' > .gitattributes; printf '"+pointer+"' > a.zip; git add -A; git commit -q -m base\n"+
		"git checkout -q -b extended; printf '"+strings.Replace(pointer, "oid", "ext-0-x sha256:"+strings.Repeat("1", 64)+"\noid", 1)+"' > a.zip; git add -A; git commit -q -m extended")
	for content, want := range map[string]error{"good": nil, "evil": errNotAsPointed, "good and more": errNotAsPointed, "": errNotAsPointed} {
		writeFile(t, store, content)
		c, err := PlanOptions{Log: io.Discard}.extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x"), "head")
		if !errors.Is(err, want) {
			t.Errorf("%q: %v, want %v", content, err, want)
		}
		if err != nil && (strings.Contains(errtext.Public(err), "a.zip") || !strings.Contains(err.Error(), `"a.zip"`)) {
			t.Errorf("the file belongs into the log alone: %v", err)
		}
		if err == nil && (len(c) != 1 || c.digest() != "" || len(c.unlike()) != 1) {
			t.Errorf("%q: %+v", content, c)
		}
	}
	writeFile(t, store, "evil")
	// Git LFS goes by the start of a pointer, whatever follows it.
	gitScript(t, repo, "git checkout -q -f main; git checkout -q -b padded; (printf '"+pointer+"'; head -c 1200 /dev/zero | tr '\\0' '\\n') > a.zip; git add -A; git commit -q -m padded")
	if err := extract(ctx, repo, "padded", filepath.Join(t.TempDir(), "x")); !errors.Is(err, errNotAsPointed) {
		t.Errorf("a pointer with many line breaks after it: %v", err)
	}
	if c, err := (PlanOptions{Log: io.Discard}).extract(ctx, repo, "extended", filepath.Join(t.TempDir(), "x"), "head"); err != nil || c.digest() == "" {
		t.Errorf("with an extension: %+v, %v", c, err)
	}
}

// With Git LFS itself, which does not look at what its store has.
func TestGitLFSStoreThatWasChanged(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs is not installed")
	}
	noGitConfig(t)
	oid := fmt.Sprintf("%x", sha256.Sum256([]byte("good")))
	repo := gitRepo(t, `
git config filter.lfs.process 'git-lfs filter-process'; echo '*.zip filter=lfs' > .gitattributes; git add -A
git update-index --add --cacheinfo "100644,$(printf '`+pointerTo("good")+`' | git hash-object -w --stdin),a.zip"; git commit -q -m base
mkdir -p .git/lfs/objects/`+oid[:2]+"/"+oid[2:4]+`; printf good > .git/lfs/objects/`+oid[:2]+"/"+oid[2:4]+"/"+oid)
	if got := extracted(t, repo, "main")("a.zip"); got != "good" {
		t.Errorf("a.zip = %q", got)
	}
	writeFile(t, filepath.Join(repo, ".git/lfs/objects", oid[:2], oid[2:4], oid), "evil")
	if err := extract(ctx, repo, "main", filepath.Join(t.TempDir(), "x")); !errors.Is(err, errNotAsPointed) {
		t.Errorf("%v", err)
	}
}

// An approval stands when the base branch changes a file whose content its
// blob fixes, and not when it changes one that a driver makes. A script of
// Git LFS that was replaced in the store runs for no plan and no apply.
func TestApprovalWhenTheBaseMoves(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	dir := t.TempDir()
	ran, script := filepath.Join(dir, "ran"), "echo good > "+filepath.Join(dir, "ran")+"\n"
	setup, _ := standInLFS(t, script, "one", "two")
	gitScript(t, f.repo, upper+setup)
	smudge, _ := git(ctx, f.repo, "config", "filter.lfs.smudge")
	object := filepath.Join(filepath.Dir(strings.TrimPrefix(smudge, "sh ")), fmt.Sprintf("%x", sha256.Sum256([]byte(script))))
	raw := func(name, content string) string { // past the filters of the test
		return "git update-index --add --cacheinfo \"100644,$(printf '" + content + "' | git hash-object -w --stdin)," + name + "\"\n"
	}
	f.commit(map[string]string{".gitattributes": "*.crlf text eol=crlf\n*.zip filter=lfs\n*.sh filter=lfs\n*.up filter=up\n", "a.crlf": "one\n", "c.up": "one\n"})
	gitScript(t, f.repo, raw("b.zip", pointerTo("one"))+"git commit -q -m zip; git checkout -q -f main; git checkout -q -b pr\n"+raw("run.sh", pointerTo(script))+`
cat > new.tf <<'E'
resource "terraform_data" "new" {
  provisioner "local-exec" { command = "sh ${path.module}/run.sh" }
}
E
git add new.tf; git commit -q -m pr; git checkout -q -f main`)
	opt := f.options("pr")
	opt.Head = f.sha("pr")
	digest := func() string {
		t.Helper()
		rep, err := Plan(ctx, opt.PlanOptions)
		if err != nil || rep.Result != report.OK {
			t.Fatalf("%+v, %v", rep, err)
		}
		return rep.Transaction.PlanDigest
	}
	approved := digest()
	gitScript(t, f.repo, "printf 'two\\n' > a.crlf; git add a.crlf\n"+raw("b.zip", pointerTo("two"))+"git commit -q -m moved; git checkout -q -f main")
	if now := digest(); now != approved {
		t.Error("the base branch changed files whose blobs fix their content, and the approval does not stand")
	}
	opt.AutoApprove, opt.Digest = false, approved

	good, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, object, strings.Replace(string(good), "good", "evil", 1))
	if _, err := Plan(ctx, opt.PlanOptions); !errors.Is(err, errNotAsPointed) {
		t.Errorf("a plan with a script that was replaced: %v", err)
	}
	if _, err := Apply(ctx, opt); !errors.Is(err, errNotAsPointed) {
		t.Errorf("an apply with a script that was replaced: %v", err)
	}
	writeFile(t, object, string(good))

	gitScript(t, f.repo, "git checkout -q -b before; git checkout -q main; echo two > c.up; git add c.up; git commit -q -m driver")
	var log strings.Builder
	opt.Log = &log
	rep, err := Apply(ctx, opt)
	if err != nil || !hasFinding(rep, "PLAN_CHANGED") || !strings.Contains(log.String(), "the approval covers files that a filter of git made") ||
		!strings.Contains(log.String(), `changed "c.up"`) {
		t.Errorf("the base changed a file that a driver makes: %+v, %v\n%s", rep, err, log.String())
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the script ran")
	}
	gitScript(t, f.repo, "git checkout -q before; git branch -q -f main before; git checkout -q main")
	if rep, err := Apply(ctx, opt); err != nil || rep.Result != report.OK {
		t.Errorf("the approved apply: %+v, %v", rep, err)
	}
	if got, _ := os.ReadFile(ran); string(got) != "good\n" {
		t.Errorf("ran: %q", got)
	}
}

// A change of very many files is in the way of one of the attributes and not
// of one that only changes configuration.
func TestManyFilesAndAttributes(t *testing.T) {
	engineBinary(t)
	noGitConfig(t)
	f := newFixture(t, ".", "", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d0" }`})
	many := map[string]string{"docs/.gitattributes": "*.md text\n"}
	for i := range 201 {
		many[fmt.Sprintf("docs/%d.md", i)] = "a\n"
	}
	f.branch("many", many)
	f.branch("config", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	f.branch("attributes", map[string]string{".gitattributes": "*.md text eol=crlf\n"})
	f.branch("below", map[string]string{"docs/deep/e.tf": "", "docs/deep/x.md": "a\n"})
	plans := map[string]report.Report{}
	for _, name := range []string{"many", "config", "attributes", "below"} {
		plans[name] = f.plan(name, nil)
	}
	if got := conflicts(t, plans["many"], plans["config"]); got != "" {
		t.Errorf("many files and configuration: %q", got)
	}
	for _, other := range []string{"attributes", "below"} {
		if got := conflicts(t, plans["many"], plans[other]); got == "" {
			t.Errorf("many files and %s do not conflict", other)
		}
	}
}

// A line ending can change what a script does: after a backslash, CR LF does
// not continue a line. So an approval that was given without the conversion is
// not one of a checkout that has it.
func TestApprovalCoversTheSettingOfLineEnds(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	touched := filepath.Join(t.TempDir(), "touched")
	f.branch("pr", map[string]string{"run.sh": "echo would run: \\\n  touch " + touched + "\n", "new.tf": `
resource "terraform_data" "new" {
  provisioner "local-exec" { command = "sh ${path.module}/run.sh" }
}`})
	opt := f.options("pr")
	opt.Head = f.sha("pr")
	planned, err := Plan(ctx, opt.PlanOptions)
	if err != nil || planned.Result != report.OK {
		t.Fatalf("%+v, %v", planned, err)
	}
	opt.AutoApprove, opt.Digest = false, planned.Transaction.PlanDigest
	gitScript(t, f.repo, "git config core.autocrlf true")
	var log strings.Builder
	opt.Log = &log
	rep, err := Apply(ctx, opt)
	if err != nil || !hasFinding(rep, "PLAN_CHANGED") || !strings.Contains(log.String(), "writes CR LF (core.autocrlf)") || !strings.Contains(log.String(), `"run.sh"`) {
		t.Errorf("%+v, %v\n%s", rep, err, log.String())
	}
	gitScript(t, f.repo, "git config --unset core.autocrlf")
	if rep, err := Apply(ctx, opt); err != nil || rep.Result != report.OK {
		t.Errorf("as it was approved: %+v, %v", rep, err)
	}
	if _, err := os.Stat(touched); err == nil {
		t.Error("the script did what the plan did not have")
	}
}

// An approval where no filter and no setting converts anything has the digest
// that v0.2.8 gives. The two values were made with that version.
func TestDigestWithoutConversionsIsThatOfBefore(t *testing.T) {
	noGitConfig(t)
	writes := []discover.Write{{Address: "terraform_data.a", Action: "update", Changed: []string{"input"},
		Change: &tfjson.Change{After: map[string]any{"input": "1"}, AfterUnknown: map[string]any{"output": true}}}}
	for want, more := range map[string]bound{
		"sha256:bf7a3ee71a6a76be6f66da05bee22d83a8b8d57d3507ec980e903f0f797151e0": {tree: "aa", fetched: "bb", moves: []discover.Move{{From: "t.x", To: "t.y"}}},
		"sha256:131812141ad5289a8bcbd050e9e9da968fe63aeab7d0dd02a82d5d46b27c22ce": {},
	} {
		if got := planDigest([]byte("key"), writes, more); got != want {
			t.Errorf("%+v: %s, want %s", more, got, want)
		}
	}
	repo := gitRepo(t, "echo '*.txt text' > .gitattributes; echo a > a.txt; git add -A; git commit -q -m base")
	c, ends, err := PlanOptions{Log: io.Discard}.extractWithLineEnds(ctx, repo, "main", filepath.Join(t.TempDir(), "x"), "head")
	if err != nil || c.digest() != "" || runtime.GOOS != "windows" && len(ends) != 0 {
		t.Errorf("nothing is converted: %+v, %q, %v", c, ends, err)
	}
}

// extract is extractTree for a checkout with all submodules.
func extract(ctx context.Context, repo, tree, dest string) error {
	return extractTree(ctx, repo, tree, dest, parts{submodules: true})
}
