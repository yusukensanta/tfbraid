package discover

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/yusukensanta/tfbraid/internal/regular"
)

// This file is about the files that a backend reads by itself because an
// argument names them, such as the settings of AWS. Such a file can name
// another server, and a program that the engine starts while it reads the
// state (DESIGN.md 13.7). So one that is in the repository belongs to the block.

// WorkTree is where the engine works that reads the shared state.
type WorkTree struct {
	// Repo is the top of it, without any link. A path of an argument is taken
	// as the engine takes it there, also where the files of a commit are read
	// elsewhere.
	Repo string
	// Recorded are the names of files in what init recorded: these are also of
	// arguments that -backend-config or a variable gave.
	Recorded []string
}

// WorkTreeOf reads what init recorded in the root module of a work tree.
func WorkTreeOf(repo, root string) (WorkTree, error) {
	w := WorkTree{Repo: repo}
	data, err := os.ReadFile(filepath.Join(repo, root, ".terraform", "terraform.tfstate"))
	if errors.Is(err, fs.ErrNotExist) {
		return w, nil
	}
	if err != nil {
		return w, fmt.Errorf("read which backend was initialized: %w", err)
	}
	var record map[string]any
	if json.Unmarshal(data, &record) != nil { // its error could quote a value
		return w, errors.New("what init recorded of the backend, in .terraform, cannot be read: run init again")
	}
	for _, kind := range []string{"backend", "state_store"} {
		w.Recorded = append(w.Recorded, namedIn("", record[kind])...)
	}
	return w, nil
}

// namesFile reports whether an argument of a backend is the name of a file
// that the backend reads, or that it runs. By the form of the name, so that it
// holds for a backend that is new. A path of the local backend is the state
// itself and has neither form, but for workspace_dir.
func namesFile(argument string) bool {
	switch argument {
	case "workspace_dir":
		return false
	case "custom_ca_bundle", // s3
		"credentials", "encryption_key", // gcs, which takes the content as well
		"command", "args": // the block exec of kubernetes
		return true
	}
	return slices.ContainsFunc([]string{"_file", "_files", "_path", "_paths", "_dir"}, func(end string) bool { return strings.HasSuffix(argument, end) })
}

// namedIn returns the texts of the arguments that name files in a value of
// JSON. argument is what the value belongs to.
func namedIn(argument string, value any) (names []string) {
	switch v := value.(type) {
	case string:
		if v != "" && namesFile(argument) {
			names = append(names, v)
		}
	case []any:
		for _, e := range v {
			names = append(names, namedIn(argument, e)...)
		}
	case map[string]any:
		for name, e := range v {
			names = append(names, namedIn(name, e)...)
		}
	}
	return names
}

// namedInBlock is namedIn for what is written out in a block. An argument that
// OpenTofu evaluates is not known here, and is in what init recorded.
func namedInBlock(b hcl.Body) (names []string) {
	attrs := map[string]hcl.Expression{}
	if native, ok := b.(*hclsyntax.Body); ok {
		for name, attr := range native.Attributes {
			attrs[name] = attr.Expr
		}
		for _, nested := range native.Blocks {
			names = append(names, namedInBlock(nested.Body)...)
		}
	} else if all, diags := b.JustAttributes(); !diags.HasErrors() { // read refuses the block otherwise
		for name, attr := range all {
			attrs[name] = attr.Expr
		}
	}
	for name, expr := range attrs {
		v, diags := expr.Value(nil)
		if diags.HasErrors() || v.ContainsMarked() || !v.IsWhollyKnown() {
			continue
		}
		text, err := ctyjson.Marshal(v, v.Type())
		var value any
		if err == nil && json.Unmarshal(text, &value) == nil && v.Type() != cty.DynamicPseudoType {
			names = append(names, namedIn(name, value)...)
		}
	}
	return names
}

// maxLinks is how many links are followed on the way to a file.
const maxLinks = 40

// spellings are the paths that a backend can take a name for: some replace
// variables of the environment and the home directory first.
func spellings(name string) []string {
	out := []string{name}
	expanded := os.ExpandEnv(name)
	if home, err := os.UserHomeDir(); err == nil && (expanded == "~" || strings.HasPrefix(expanded, "~/")) {
		expanded = home + expanded[1:]
	}
	if expanded != name && expanded != "" {
		out = append(out, expanded)
	}
	return out
}

// find follows a path as the engine does in the root module of the work tree
// w, in the files of repo, which is the work tree or a checkout of a commit.
// file is where it ends, relative to the repository, and "" if that is
// elsewhere. links says which links of the repository were on the way, and
// where they lead: a commit can change them. missing says that nothing is
// there.
func (w WorkTree) find(repo, root, name string) (file, links string, missing bool, err error) {
	in := func(p string) (string, bool) {
		rel, err := filepath.Rel(w.Repo, p)
		return rel, err == nil && filepath.IsLocal(rel)
	}
	split := func(p string) []string { return strings.Split(filepath.ToSlash(p), "/") }
	at := filepath.Join(w.Repo, root)
	start := func(p string) []string {
		if filepath.IsAbs(p) {
			volume := filepath.VolumeName(p)
			at, p = volume+string(filepath.Separator), p[len(volume):]
		}
		return split(p)
	}
	rest := start(name)
	for followed := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, part)
		rel, inside := in(next)
		real := next
		if inside {
			real = filepath.Join(repo, rel)
		}
		info, err := os.Lstat(real)
		switch {
		case err != nil && inside && (errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.ENOTDIR)):
			return "", links, false, nil // no file can have the name
		case err != nil && inside && errors.Is(err, fs.ErrNotExist):
			return filepath.ToSlash(filepath.Join(append([]string{rel}, rest...)...)), links, true, nil
		case err != nil && !inside:
			return "", links, false, nil // not there, or not to be seen: nothing of a commit
		case err != nil:
			return "", "", false, err
		case info.Mode()&fs.ModeSymlink == 0:
			at = next
			continue
		}
		if followed++; followed > maxLinks {
			return "", "", false, errors.New("too many links")
		}
		to, err := os.Readlink(real)
		if err != nil {
			return "", "", false, err
		}
		if inside {
			links += filepath.ToSlash(rel) + " -> " + to + "\n"
		}
		rest = append(start(to), rest...)
	}
	if rel, inside := in(at); inside {
		return filepath.ToSlash(rel), links, false, nil
	}
	return "", links, false, nil
}

// addFiles adds to what a block is made of the files of the repository that its
// arguments name.
func (r *backendReader) addFiles(to *Backend, b hcl.Body) error {
	// Each once and in an order of their own, so that two trees that say the same
	// have the same digests.
	arguments := append(namedInBlock(b), r.work.Recorded...)
	slices.Sort(arguments)
	for _, argument := range slices.Compact(arguments) {
		for _, name := range spellings(argument) {
			if strings.ContainsAny(name, "{\n") {
				continue // the content of credentials, which some arguments take in place of a name
			}
			to.names = append(to.names, name)
			file, links, missing, err := r.work.find(r.repo, r.root, name)
			if err != nil {
				return &UnreadableBackend{to.File, "an argument names a file that cannot be found"}
			}
			if file == "" && links == "" {
				continue // of the job
			}
			digest := "none"
			if !missing && file != "" {
				if digest, err = digestOf(filepath.Join(r.repo, filepath.FromSlash(file))); err != nil {
					return &UnreadableBackend{to.File, "an argument names a file that cannot be read"}
				}
			}
			where := file
			if where == "" {
				where, _, _ = strings.Cut(links, " -> ")
			}
			// Two arguments can lead to one file, each by links of its own.
			key := "file " + where
			to.behind[key] = source{file: where, digest: hash(to.behind[key].digest + links + digest), named: true, missing: missing}
		}
	}
	return nil
}

// digestOf is a digest of a file, or of everything in a directory.
func digestOf(name string) (string, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		data, err := regular.ReadPath(name)
		return hash(string(data)), err
	}
	var all strings.Builder
	err = filepath.WalkDir(name, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if err == nil && (d.Name() == ".git" || d.Name() == ".terraform") {
				return fs.SkipDir
			}
			return err
		}
		rel, _ := filepath.Rel(name, p)
		content := ""
		if d.Type()&fs.ModeSymlink != 0 {
			content, err = os.Readlink(p)
		} else {
			var data []byte
			data, err = regular.ReadPath(p)
			content = string(data)
		}
		all.WriteString(hash(rel) + hash(content))
		return err
	})
	return hash(all.String()), err
}

// LeaveOut takes out of the blocks of a work tree the files that arguments name
// and that are of no commit: want, the blocks of a commit, does not have them,
// and tracked says that git does not have them either. The job wrote them.
func LeaveOut(got, want []Backend, tracked func(file string) (bool, error)) error {
	for _, b := range got {
		for name, s := range b.behind {
			if !s.named || s.missing {
				continue
			}
			for _, w := range want {
				if of := w.behind[name]; of.missing {
					has, err := tracked(s.file)
					if err != nil {
						return err
					}
					if !has {
						b.behind[name] = of
					}
				}
			}
		}
	}
	return nil
}

// NamesOf returns the paths of files that the arguments of the blocks name, as
// they are written, and as a backend can take them that replaces variables of
// the environment and the home directory. They are of every file, in the
// repository or not, there or not: such a file can have settings that name
// something of the repository in turn. What init recorded in the work tree
// that the blocks were read for is among them.
func NamesOf(blocks []Backend) []string {
	var out []string
	for _, b := range blocks {
		out = append(out, b.names...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// RecordedNames is NamesOf for what init recorded alone, for a root module
// whose blocks cannot be read.
func (w WorkTree) RecordedNames() []string {
	var out []string
	for _, argument := range w.Recorded {
		for _, name := range spellings(argument) {
			if !strings.ContainsAny(name, "{\n") {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// NamedFiles returns the files, by their whole path, that are in the repository
// of the work tree and that arguments of its backend name.
func (w WorkTree) NamedFiles(root string, tofu bool) ([]string, error) {
	blocks, err := BackendsIn(w.Repo, root, tofu, w)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, b := range blocks {
		for _, s := range b.behind {
			if s.named && !s.missing {
				out = append(out, filepath.Join(w.Repo, filepath.FromSlash(s.file)))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Named returns those of the names that lead to a file in the repository of the
// work tree, by its whole path, as an engine takes them in the root module.
func (w WorkTree) Named(root string, names []string) ([]string, error) {
	var out []string
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "{\n") {
			continue
		}
		file, _, missing, err := w.find(w.Repo, root, name)
		if err != nil {
			return nil, errors.New("a file of settings that the environment names cannot be found: a link on the way cannot be followed")
		}
		if file != "" && !missing {
			out = append(out, filepath.Join(w.Repo, filepath.FromSlash(file)))
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
