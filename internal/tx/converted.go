package tx

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
)

// converted is a file of a checkout that is not as the commit has it: a
// filter of git, or a rule for line endings, gave other content. The ID of
// the tree says nothing about that content.
type converted struct {
	path     string // from the top of the whole checkout
	sum      string // SHA-256 of what was written
	lineEnds bool   // nothing but line endings differs
	// follows says that the approval of a plan does not cover this content by
	// itself. The blob is a pointer of Git LFS, which has the hash of it; or
	// only line endings differ. Those the blob does not fix, and they can
	// change what a script does: the setting that makes them is covered in
	// place of the files (crlf), and what the attributes ask for is of the
	// commits.
	follows bool
}

// conversions are the converted files of one checkout.
type conversions []converted

// digest stands for the path and the content of each file that the approval
// of a plan covers by itself, in order, or is empty if there is none. The
// others (converted.follows) may change with the base branch, which may move on
// (DESIGN.md 13.2). It can be of a secret, such as a file that a filter
// decrypted, so it is published only keyed (planDigest).
func (c conversions) digest() string {
	var files [][2]string
	for _, f := range c {
		if !f.follows {
			files = append(files, [2]string{f.path, f.sum})
		}
	}
	if len(files) == 0 {
		return ""
	}
	slices.SortFunc(files, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
	sum := sha256.New()
	json.NewEncoder(sum).Encode(files)
	return hex.EncodeToString(sum.Sum(nil))
}

// unlike returns the files that differ in more than their line endings: whoever
// reads the commit does not see what they are.
func (c conversions) unlike() []string {
	var out []string
	for _, f := range c {
		if !f.lineEnds {
			out = append(out, f.path)
		}
	}
	return out
}

// convertedConfig is what is wrong with configuration that a filter made.
const convertedConfig = "a file of the configuration, or the lock file of the providers, that a filter of git changes in more than its line endings: " +
	"who reads the commit would not see what is planned"

// configuration refuses the checkout if a file that the engine reads as
// configuration in one of the module directories, or the lock file, was
// changed by a filter in more than its line endings. A name can be a link to
// the file that has the content.
func (c conversions) configuration(checkout string, dirs ...string) error {
	unlike := c.unlike()
	if len(unlike) == 0 {
		return nil
	}
	top, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(checkout, dir))
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !discover.IsConfigFile(e.Name()) && e.Name() != lockFile {
				continue
			}
			real, err := filepath.EvalSymlinks(filepath.Join(checkout, dir, e.Name()))
			if err != nil {
				continue // a link to nothing: the engine says so
			}
			if rel, err := filepath.Rel(top, real); err == nil && slices.Contains(unlike, filepath.ToSlash(rel)) {
				return unsupported{file: path.Join(filepath.ToSlash(dir), e.Name()), what: convertedConfig}
			}
		}
	}
	return nil
}

// modules returns the directories of the modules of a configuration.
func modules(cfg discover.Config) []string {
	var dirs []string
	for _, m := range cfg {
		dirs = append(dirs, m.Dir)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// watch passes on what is written for a file and tells whether that is the
// blob of the commit. The ID of a blob covers its size before its content, so
// the size of the blob is taken, and other content of that size has another
// ID.
type watch struct {
	in   io.Reader
	size int64
	blob hash.Hash
	sum  hash.Hash
}

func newWatch(e treeEntry, in io.Reader) *watch {
	w := &watch{blob: sha1.New(), sum: sha256.New()}
	if len(e.object) == 64 {
		w.blob = sha256.New()
	}
	io.WriteString(w.blob, "blob "+strconv.FormatInt(e.size, 10)+"\x00")
	w.in = io.TeeReader(in, io.MultiWriter(w.blob, w.sum))
	return w
}

func (w *watch) Read(p []byte) (int, error) {
	n, err := w.in.Read(p)
	w.size += int64(n)
	return n, err
}

func (w *watch) isBlob(e treeEntry) bool {
	return w.size == e.size && hex.EncodeToString(w.blob.Sum(nil)) == e.object
}

// content is what was written for a file.
type content struct {
	sum  string // SHA-256
	size int64
}

// pointed matches a pointer of Git LFS without extensions, which gives the
// hash and the size of the content. With an extension, the hash is that of
// what another program makes the content from.
var pointed = regexp.MustCompile(`^\s*version \S+\r?\noid sha256:([0-9a-f]{64})\r?\nsize ([0-9]{1,18})\s*$`)

// record compares the files that were converted with their blobs, and adds
// them to what the caller of the checkout asked for.
//
// Content that is not what its pointer says was damaged or replaced: Git LFS
// checks a download, and not what the clone has already. It is an error.
func (f *filters) record(ctx context.Context, written *os.Root, files []treeEntry, contents map[string]content) error {
	return catFiles(ctx, f.repo, files, func(e treeEntry, in io.Reader) error {
		name, got := path.Join(f.prefix, e.path), contents[e.path]
		pointer, blob, err := startsAsPointer(in)
		if err != nil {
			return err
		}
		if pointer {
			// The start, like Git LFS, whatever follows it.
			text, err := io.ReadAll(io.LimitReader(blob, lfsPointerSize))
			if err != nil {
				return err
			}
			says := pointed.FindSubmatch(text)
			if says != nil && (string(says[1]) != got.sum || string(says[2]) != strconv.FormatInt(got.size, 10)) {
				return &filterError{file: name, err: errNotAsPointed}
			}
			f.converted(converted{path: name, sum: got.sum, follows: says != nil})
			return nil
		}
		file, err := written.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		same, err := sameButLineEnds(blob, file)
		if err != nil {
			return err
		}
		f.converted(converted{path: name, sum: got.sum, lineEnds: same, follows: same})
		return nil
	})
}

func (f *filters) converted(c converted) {
	if f.need.converted != nil {
		*f.need.converted = append(*f.need.converted, c)
	}
}

// sameButLineEnds reports whether two texts are the same if CR LF counts as
// LF in both.
func sameButLineEnds(a, b io.Reader) (bool, error) {
	x, y := &unixText{in: bufio.NewReader(a)}, &unixText{in: bufio.NewReader(b)}
	for {
		p, errX := x.next()
		q, errY := y.next()
		switch {
		case errX != nil && errX != io.EOF:
			return false, errX
		case errY != nil && errY != io.EOF:
			return false, errY
		case errX != nil || errY != nil:
			return errX != nil && errY != nil, nil
		case p != q:
			return false, nil
		}
	}
}

type unixText struct{ in *bufio.Reader }

func (t *unixText) next() (byte, error) {
	c, err := t.in.ReadByte()
	if err != nil || c != '\r' {
		return c, err
	}
	if after, _ := t.in.Peek(1); len(after) == 1 && after[0] == '\n' {
		return t.in.ReadByte()
	}
	return c, nil
}

// logConverted names the files of a checkout that the commit does not show as
// they are.
func (opt PlanOptions) logConverted(what string, c conversions) {
	var ends []string
	for _, f := range c {
		if f.lineEnds {
			ends = append(ends, strconv.Quote(f.path))
		}
	}
	for some := range slices.Chunk(ends, 20) {
		opt.logf("%s: git converted the line endings of %s", what, strings.Join(some, ", "))
	}
	for _, f := range c {
		switch {
		case f.lineEnds:
		case f.follows:
			opt.logf("%s: %q has the content that Git LFS keeps, which the pointer in the commit fixes", what, f.path)
		default:
			opt.logf("%s: a filter of git changed %q: it is not what the commit has, and the approval of a plan covers its content", what, f.path)
		}
	}
}

// extract makes a checkout for a command. Files of Git LFS below LeaveLFS
// stay pointers. what names the checkout in the log, which says how many
// stayed and which files are not as the commit has them.
func (opt PlanOptions) extract(ctx context.Context, repo, tree, dest, what string) (conversions, error) {
	files, _, err := opt.extractWithLineEnds(ctx, repo, tree, dest, what)
	return files, err
}

// extractWithLineEnds is extract and tells by which settings the checkout has
// CR LF (parts.lineEnds).
func (opt PlanOptions) extractWithLineEnds(ctx context.Context, repo, tree, dest, what string) (conversions, []string, error) {
	left := 0
	var files []converted
	var ends []string
	err := extractTree(ctx, repo, tree, dest, parts{submodules: true, apart: opt.Isolate != nil, leave: below(opt.LeaveLFS), left: &left, converted: &files, lineEnds: &ends})
	if left > 0 {
		opt.logf("%s: %d files of Git LFS are left as pointers, as lfs.leave of %s says", what, left, config.Path)
	}
	opt.logConverted(what, files)
	return files, ends, err
}

// below returns a function that says whether a file is one of the names or in
// a directory of that name. All are from the top of the checkout.
func below(names []string) func(file string) bool {
	return func(file string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return file == n || strings.HasPrefix(file, n+"/") })
	}
}
