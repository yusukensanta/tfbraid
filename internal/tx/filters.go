package tx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// filters gives the regular files of one tree as a checkout by git has them:
// line endings, working-tree-encoding, ident, and the filter drivers of the
// git configuration, Git LFS among them (DESIGN.md 13.7, "Checkout").
//
// Git converts and tfbraid writes, so that no version of git decides where a
// file of a commit lands. Git is told that its work tree is a directory of
// tfbraid's own. All that is in there is the .gitattributes files of the tree
// and an empty .lfsconfig:
//   - the attributes are those of the tree, whatever is checked out;
//   - Git LFS reads the .lfsconfig of the work tree, else that of the index,
//     else that of HEAD. A commit names a server there, to which a request
//     with credentials would go. The empty file stands before all of them;
//   - a filter runs at the top of the work tree. A command of the git
//     configuration that is a relative path finds no file of a commit there.
type filters struct {
	workTree string
	env      []string
	// global are options that stand before the command of git, and disabled
	// those that turn every driver off in their place.
	global, disabled []string
	repo             string
	prefix           string // where the tree is in the checkout
	need             parts
}

// leaves says whether a file stays a pointer if it is one.
func (f *filters) leaves(e treeEntry) bool {
	return f.need.leave != nil && f.need.leave(path.Join(f.prefix, e.path))
}

// attributeSource is a variable for the test of a git that does not know it.
var attributeSource = attributesOf

// requiredEnv holds the value for --config-env, which takes the name of a
// filter with any character in it; -c would end the name at an equals sign.
const (
	requiredEnv = "TFBRAID_FILTER_REQUIRED"
	offEnv      = "TFBRAID_FILTER_OFF"
	emptyEnv    = "TFBRAID_FILTER_NONE"
)

// newFilters prepares the directory workTree, which is empty, for the tree of
// the repository.
func newFilters(ctx context.Context, repo, tree string, files []treeEntry, workTree, prefix string, need parts) (*filters, error) {
	gitDir, err := git(ctx, repo, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	for _, e := range files {
		if first, _, below := strings.Cut(e.path, "/"); below && strings.EqualFold(first, ".lfsconfig") {
			return nil, unsupported{file: path.Join(prefix, first), what: "a directory of the name .lfsconfig, which is a file for Git LFS"}
		}
	}
	root, err := os.OpenRoot(workTree)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// Git before 2.41 does not know GIT_ATTR_SOURCE and reads these files.
	// With it, the variable stands before attr.tree of the configuration.
	attributes := slices.DeleteFunc(slices.Clone(files), func(e treeEntry) bool { return path.Base(e.path) != ".gitattributes" })
	err = catFiles(ctx, repo, attributes, func(e treeEntry, content io.Reader) error {
		return writeEntry(root, e.path, e.mode, content)
	})
	if err != nil {
		return nil, err
	}
	if err := writeNew(root, ".lfsconfig", nil); err != nil {
		return nil, err
	}
	f := &filters{workTree: workTree, repo: repo, prefix: prefix, need: need, env: append(attributeSource(tree),
		"GIT_DIR="+gitDir, "GIT_WORK_TREE="+workTree, requiredEnv+"=true", offEnv+"=false", emptyEnv+"=")}
	settings, err := f.settings(ctx)
	if ends := crlf(settings, runtime.GOOS == "windows"); ends != "" && need.lineEnds != nil {
		if prefix != "" {
			ends = "submodule: " + ends
		}
		*need.lineEnds = union(*need.lineEnds, []string{ends})
	}
	for _, name := range drivers(settings) {
		set := "--config-env=filter." + name
		f.global = append(f.global, set+".required="+requiredEnv)
		f.disabled = append(f.disabled, set+".required="+offEnv, set+".smudge="+emptyEnv, set+".process="+emptyEnv)
	}
	return f, err
}

// setting is a value of the git configuration. Without an equals sign it is
// not given, which means true.
type setting struct {
	value string
	given bool
}

// settings returns what the git configuration says about conversions, by key:
// the commands of the filter drivers, core.autocrlf, and core.eol.
func (f *filters) settings(ctx context.Context) (map[string]setting, error) {
	out, err := gitWith(ctx, f.workTree, f.env, "config", "-z", "--get-regexp", `^(core\.(autocrlf|eol)|filter\..*\.(smudge|process))$`)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return nil, nil // no such setting
	}
	if err != nil {
		return nil, err
	}
	found := map[string]setting{} // the last value counts
	for entry := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		key, value, given := strings.Cut(entry, "\n")
		found[key] = setting{value, given}
	}
	return found, nil
}

// drivers returns the names of the filter drivers that have a command for a
// checkout. Every one is made required. Where a driver is not, git goes on
// without it when it fails: the file would be unconverted, with no sign of it,
// and could be so in one of base and head only.
func drivers(settings map[string]setting) []string {
	var names []string
	for key, s := range settings {
		if strings.HasPrefix(key, "filter.") && s.value != "" { // an empty command is how a user turns a filter off
			names = append(names, strings.TrimPrefix(key[:strings.LastIndex(key, ".")], "filter."))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// crlf returns the setting by which a checkout writes CR LF where a commit
// has LF, or "" if the git configuration has none that does. It is the rule of
// git: core.autocrlf comes first, and core.eol is the system's unless it says
// otherwise. What .gitattributes asks for is of the commit.
func crlf(settings map[string]setting, windows bool) string {
	auto, set := settings["core.autocrlf"]
	switch value := strings.ToLower(auto.value); {
	case set && value == "input":
		return ""
	case set && (!auto.given || !slices.Contains([]string{"", "false", "no", "off", "0"}, value)):
		return "core.autocrlf"
	}
	switch strings.ToLower(settings["core.eol"].value) {
	case "crlf":
		return "core.eol"
	case "lf":
		return ""
	}
	if windows {
		return "core.eol"
	}
	return ""
}

// checkout calls write with every file, and records those that are not as the
// commit has them.
func (f *filters) checkout(ctx context.Context, written *os.Root, files []treeEntry, write func(treeEntry, io.Reader) error) error {
	if err := f.encodings(ctx, files); err != nil {
		return err
	}
	var differ []treeEntry
	contents := map[string]content{}
	err := f.each(ctx, files, func(e treeEntry, in io.Reader) error {
		seen := newWatch(e, in)
		if err := write(e, seen); err != nil {
			return err
		}
		if !seen.isBlob(e) {
			differ = append(differ, e)
			contents[e.path] = content{hex.EncodeToString(seen.sum.Sum(nil)), seen.size}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return f.record(ctx, written, differ, contents)
}

// encodings refuses a file that git cannot give in the encoding that its
// attribute working-tree-encoding names. Git then prints an error, gives the
// file as it is, and ends well. So such files are converted once by themselves
// with every driver off: whatever git prints then, in whichever language, is
// about the conversion, but for what it prints about the attributes alone.
func (f *filters) encodings(ctx context.Context, files []treeEntry) error {
	const attribute = "working-tree-encoding"
	if len(files) == 0 {
		return nil
	}
	var names strings.Builder
	byPath := map[string]treeEntry{}
	for _, e := range files {
		names.WriteString(e.path + "\x00")
		byPath[e.path] = e
	}
	cmd, stderr := f.command(ctx, nil, "check-attr", "-z", "--stdin", attribute)
	cmd.Env = untraced(cmd.Env)
	cmd.Stdin = strings.NewReader(names.String())
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("git check-attr: %w", cmpErr(ctx.Err(), err))
	}
	said := map[string]bool{}
	for line := range strings.Lines(stderr.String()) {
		said[strings.TrimSpace(line)] = true
	}
	// <path> NUL <attribute> NUL <value> NUL
	fields := strings.Split(string(out), "\x00")
	var batch []treeEntry
	for i := 0; i+2 < len(fields); i += 3 {
		e, known := byPath[fields[i]]
		if value := fields[i+2]; !known || value == "unspecified" || value == "unset" {
			continue
		}
		if !blankStart(e.path) {
			batch = append(batch, e)
		} else if err := f.encodes(ctx, []treeEntry{e}, said); err != nil {
			return err
		}
	}
	return f.encodes(ctx, batch, said)
}

// encodes converts files in one process. What git prints does not say for
// certain which file it is about, so if it prints something, each half is
// tried by itself, down to one file.
func (f *filters) encodes(ctx context.Context, files []treeEntry, said map[string]bool) error {
	if len(files) == 0 {
		return nil
	}
	args := []string{"cat-file", "--filters", "--path=" + files[0].path, files[0].object}
	var requests strings.Builder
	if len(files) > 1 {
		args = []string{"cat-file", "--batch", "--filters", "-z"}
		for _, e := range files {
			requests.WriteString(e.object + " " + e.path + "\x00")
		}
	}
	cmd, stderr := f.command(ctx, f.disabled, args...)
	cmd.Env = untraced(cmd.Env)
	cmd.Stdin = strings.NewReader(requests.String())
	cmd.Stdout = io.Discard
	err := cmd.Run()
	for line := range strings.Lines(stderr.String()) {
		if line = strings.TrimSpace(line); err == nil && line != "" && !said[line] {
			err = errEncoding
		}
	}
	switch {
	case err == nil:
		return nil
	case len(files) == 1 || ctx.Err() != nil:
		return f.failed(ctx, files[0], err, stderr)
	}
	half := len(files) / 2
	if err := f.encodes(ctx, files[:half], said); err != nil {
		return err
	}
	return f.encodes(ctx, files[half:], said)
}

// untraced takes out of an environment what makes git print what it does,
// which is not about a file.
func untraced(env []string) []string {
	return slices.DeleteFunc(env, func(v string) bool {
		return strings.HasPrefix(v, "GIT_TRACE") || strings.HasPrefix(v, "GIT_CURL_VERBOSE")
	})
}

func cmpErr(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

// blankStart reports whether a path begins with a blank. A batch of git drops
// those, and the attributes would be those of another name.
func blankStart(name string) bool {
	return strings.HasPrefix(name, " ") || strings.HasPrefix(name, "\t")
}

// heldOutput is how long a command waits for that. It is a variable for the
// test.
var heldOutput = 5 * time.Second

// command returns a git command that applies the filters.
func (f *filters) command(ctx context.Context, global []string, args ...string) (*exec.Cmd, *bytes.Buffer) {
	cmd := config.GitCommand(ctx, f.workTree, slices.Concat(global, args)...)
	cmd.Env = append(cmd.Env, f.env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	// A process that a filter leaves behind, such as a connection of ssh that
	// is kept, holds the pipe of standard error.
	cmd.WaitDelay = heldOutput
	return cmd, &stderr
}

// each calls write with the content of each file. One process of git serves
// them all, and so one process of Git LFS.
//
// The size that git reports is that from before the filters, so it does not
// say where a file ends. After each file git is asked for an object with a
// random name, and its answer, that there is none, marks the end. No content
// can have the mark: it is made after the commit was.
func (f *filters) each(ctx context.Context, files []treeEntry, write func(treeEntry, io.Reader) error) error {
	files, err := f.leavePointers(ctx, files, write)
	if err != nil {
		return err
	}
	batch, alone := make([]treeEntry, 0, len(files)), []treeEntry(nil)
	for _, e := range files {
		if blankStart(e.path) {
			alone = append(alone, e)
		} else {
			batch = append(batch, e)
		}
	}
	if err := f.batch(ctx, batch, write); err != nil {
		return err
	}
	for _, e := range alone {
		cmd, stderr := f.command(ctx, f.global, "cat-file", "--filters", "--path="+e.path, e.object)
		var out bytes.Buffer
		cmd.Stdout = &out
		end, err := engine.Together(cmd)
		if err != nil {
			return err
		}
		err = cmd.Run()
		end(ctx.Err() != nil)
		if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
			return f.failed(ctx, e, err, stderr)
		}
		if err := f.pass(e, &out, write); err != nil {
			return err
		}
	}
	return nil
}

// leavePointers writes the pointers that are to stay as git stores them, and
// returns the files that are left for the filters. No filter sees such a
// pointer, so it stays one with Git LFS and without, in base and head alike.
// Git LFS goes by the start of a file and not by its size, and so does this.
func (f *filters) leavePointers(ctx context.Context, files []treeEntry, write func(treeEntry, io.Reader) error) (rest []treeEntry, err error) {
	var stay []treeEntry
	for _, e := range files {
		if f.leaves(e) {
			stay = append(stay, e)
		} else {
			rest = append(rest, e)
		}
	}
	err = catFiles(ctx, f.repo, stay, func(e treeEntry, content io.Reader) error {
		pointer, blob, err := startsAsPointer(content)
		if err != nil {
			return err
		}
		if !pointer {
			rest = append(rest, e)
			return nil
		}
		if f.need.left != nil {
			*f.need.left++
		}
		return write(e, blob)
	})
	return rest, err
}

// startsAsPointer reports whether content is a pointer of Git LFS, and
// returns the whole of it.
func startsAsPointer(content io.Reader) (bool, io.Reader, error) {
	in := bufio.NewReaderSize(content, lfsPointerSize)
	start, err := in.Peek(lfsPointerSize)
	if err != nil && err != io.EOF {
		return false, nil, err
	}
	return isLFSPointer(start), in, nil
}

func (f *filters) batch(ctx context.Context, files []treeEntry, write func(treeEntry, io.Reader) error) error {
	if len(files) == 0 {
		return nil
	}
	name := "tfbraid." + rand.Text() + ".end"
	var requests strings.Builder
	for _, e := range files {
		requests.WriteString(e.object + " " + e.path + "\x00" + name + "\x00")
	}
	// With an error of our own, git must not go on and fetch the rest.
	running, stop := context.WithCancel(ctx)
	defer stop()
	cmd, stderr := f.command(running, f.global, "cat-file", "--batch", "--filters", "-z")
	cmd.Stdin = strings.NewReader(requests.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// Git LFS goes on with a download when git alone is killed.
	end, err := engine.Together(cmd)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		end(true)
		return err
	}
	out := bufio.NewReaderSize(stdout, 64<<10)
	mark := []byte("\n" + name + " missing\n")
	for _, e := range files {
		err := f.one(e, out, mark, write)
		if errors.Is(err, errCutOff) {
			// Git ended before the file did, and says why.
			ended := cmd.Wait()
			end(ctx.Err() != nil)
			return f.failed(ctx, e, ended, stderr)
		}
		if err != nil {
			stop()
			cmd.Wait()
			end(true)
			return err
		}
	}
	// Every file is there to its mark: how git ends now changes nothing.
	cmd.Wait()
	end(false)
	return nil
}

// one reads the answer for one file up to its mark.
func (f *filters) one(e treeEntry, out *bufio.Reader, mark []byte, write func(treeEntry, io.Reader) error) error {
	// <object> SP <type> SP <size> LF, or <object> SP "missing" LF
	header, err := out.ReadString('\n')
	if err != nil {
		return errCutOff
	}
	if fields := strings.Fields(header); len(fields) != 3 || fields[1] != "blob" {
		return &filterError{file: path.Join(f.prefix, e.path), err: errNoObject}
	}
	content := &untilMark{in: out, mark: mark}
	if err := f.pass(e, content, write); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, content)
	return err
}

// pass gives the content of a file on, unless it is a pointer that a filter
// should have replaced.
func (f *filters) pass(e treeEntry, content io.Reader, write func(treeEntry, io.Reader) error) error {
	pointer, in, err := startsAsPointer(content)
	if err != nil {
		return err
	}
	if pointer && !f.leaves(e) {
		return unsupported{file: path.Join(f.prefix, e.path), what: pointerLeft, fix: pointerFix}
	}
	return write(e, in)
}

// errCutOff says that the output of git ended before the mark.
var errCutOff = errors.New("git ended before it gave the whole file")

// errEncoding says that git could not convert a file and went on.
var errEncoding = errors.New("git could not give the file in the encoding that .gitattributes names")

// errNotAsPointed says that the content of a file of Git LFS is not the one
// that its pointer names.
var errNotAsPointed = errors.New("the content does not have the hash and the size of its pointer")

// errNoObject says that git does not have the object of a file.
var errNoObject = errors.New("the repository lacks the object")

// untilMark reads up to a mark and takes the mark out of the input.
type untilMark struct {
	in   *bufio.Reader
	mark []byte
	done bool
}

func (r *untilMark) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	if _, err := r.in.Peek(len(r.mark)); err == io.EOF {
		return 0, errCutOff
	} else if err != nil {
		return 0, err
	}
	seen, _ := r.in.Peek(r.in.Buffered())
	// What can be the beginning of the mark waits for the rest.
	n := len(seen) - len(r.mark) + 1
	if i := bytes.Index(seen, r.mark); i == 0 {
		r.done = true
		r.in.Discard(len(r.mark))
		return 0, io.EOF
	} else if i > 0 {
		n = i
	}
	n = copy(p, seen[:n])
	r.in.Discard(n)
	return n, nil
}

// filterError is the error of a file that git could not convert. What git and
// the filter printed can hold anything, the address of a server with its
// credentials included, and the name of the file is one that the author of a
// commit chose, who can also make the fetch fail: both are for the log. Brief
// is for a report (errtext.Public) and has words of tfbraid only.
type filterError struct {
	file   string
	lfs    bool  // it is a file of Git LFS
	err    error // how git ended: never what it printed
	output string
}

func (f *filters) failed(ctx context.Context, e treeEntry, err error, stderr *bytes.Buffer) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		err = errCutOff
	}
	failed := &filterError{file: path.Join(f.prefix, e.path), err: err, output: withoutSecrets(strings.TrimSpace(stderr.String()))}
	// Which driver it was is not asked: what the commit has tells whether the
	// content is on a server. If that cannot be read, the error is as good.
	catFiles(ctx, f.repo, []treeEntry{e}, func(_ treeEntry, blob io.Reader) (err error) {
		failed.lfs, _, err = startsAsPointer(blob)
		return err
	})
	return failed
}

func (e *filterError) Unwrap() error { return e.err }

// Error has the name and the output on lines of their own, which the log marks
// as text that tfbraid passes on (logline).
func (e *filterError) Error() string {
	return e.Brief() + "\nthe file: " + strconv.Quote(e.file) + "\n" + e.output
}

func (e *filterError) Brief() string {
	why := "a filter of the git configuration, or a conversion that .gitattributes asks for, failed"
	if e.lfs {
		why = "Git LFS could not fetch the content. It asks the server that the git configuration names, " +
			"by lfs.url or the URL of the remote, and never one that .lfsconfig of a commit names"
	}
	if e.err == errNotAsPointed {
		return "the content of a file of Git LFS is not what its pointer in the commit says: what this clone has of it was damaged or replaced, " +
			"or a filter changed it. Nothing was made from it. Remove it from the store of Git LFS in the clone (git lfs fsck finds it), or use a fresh clone. " +
			"Which file it is, is in the log of this run, on standard error, and not in this report"
	}
	return fmt.Sprintf("git could not make a file of the commit as a checkout has it: %s (git cat-file: %v). "+
		"Which file it is, and what git printed, is in the log of this run, on standard error, and not in this report", why, errtext.Public(e.err))
}

// address finds the URLs in a text.
var address = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// withoutSecrets returns what a program printed without the parts of every URL
// that can hold a credential. Git LFS names the URL of the remote in its
// errors, with the password if it has one, and that of a download, whose
// query is a signature.
func withoutSecrets(text string) string {
	return address.ReplaceAllStringFunc(text, func(url string) string {
		scheme, rest, _ := strings.Cut(url, "://")
		host, _, _ := strings.Cut(rest, "/")
		if i := strings.LastIndex(host, "@"); i >= 0 {
			rest = rest[i+1:]
		}
		if i := strings.IndexAny(rest, "?#"); i >= 0 {
			rest = rest[:i]
		}
		return scheme + "://" + rest
	})
}

// refiltered returns the files that have the same content in the commits of
// base and head and another one in their checkouts, because the change alters
// the attributes: whoever reads such a file reads something that the change
// wrote. files are those that differ between the commits, and the checkouts
// are compared only if a file of attributes is among them.
func refiltered(files []string, base, head string) ([]string, error) {
	if !slices.ContainsFunc(files, func(f string) bool { return path.Base(f) == ".gitattributes" }) {
		return nil, nil
	}
	known := map[string]bool{}
	for _, f := range files {
		known[f] = true
	}
	var out []string
	err := filepath.WalkDir(head, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(head, name)
		if err != nil {
			return err
		}
		file := filepath.ToSlash(rel)
		if known[file] && d.IsDir() {
			return filepath.SkipDir // a submodule at another commit: all of it has changed
		}
		if known[file] || !d.Type().IsRegular() {
			return nil
		}
		same, err := sameContent(filepath.Join(base, rel), name)
		if err == nil && !same {
			out = append(out, file)
		}
		return err
	})
	return out, err
}

// sameContent reports whether two files have the same bytes. A file that is
// not there has none.
func sameContent(a, b string) (bool, error) {
	x, err := os.Open(a)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	defer x.Close()
	y, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer y.Close()
	p, q := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, errX := io.ReadFull(x, p)
		m, errY := io.ReadFull(y, q)
		for _, err := range []error{errX, errY} {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return false, err
			}
		}
		if !bytes.Equal(p[:n], q[:m]) {
			return false, nil
		}
		if errX != nil || errY != nil {
			return true, nil
		}
	}
}
