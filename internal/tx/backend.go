package tx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// backendOf reads which backend configuration a root module has. A block that
// cannot be read is unsupported: nothing could be compared with it.
//
// checkout has the files, and repo is the work tree in which the engine runs
// that reads the shared state: what init recorded there names files that
// belong to the configuration, too.
func backendOf(repo, checkout, rootDir string, tofu bool) ([]discover.Backend, error) {
	work, err := discover.WorkTreeOf(repo, rootDir)
	if err != nil {
		return nil, err
	}
	blocks, err := discover.BackendsIn(checkout, rootDir, tofu, work)
	var bad *discover.UnreadableBackend
	if errors.As(err, &bad) {
		return nil, unsupported{file: path.Join(filepath.ToSlash(rootDir), bad.File), detail: bad.Detail,
			what: "a file from which tfbraid cannot read where the state is kept (a backend, cloud, or state_store block)"}
	}
	return blocks, err
}

// changesBackend refuses a change whose configuration has another backend
// configuration than its base (DESIGN.md 13.7, "The backend of a change").
// The state that is read and written is that of the work tree's backend, and
// the coordinator is that of the base branch: a change of the block would
// part the two.
func changesBackend(rootDir string, base, head []discover.Backend) error {
	b, added, differ := discover.OtherBackend(base, head)
	if !differ {
		return nil
	}
	side := "the change has it, and the base does not have the same"
	if !added {
		side = "the base has it, and the change does not"
	}
	file := path.Join(filepath.ToSlash(rootDir), b.File)
	if b.Behind != "" {
		file, side = b.BehindFile, fmt.Sprintf("the block is the same, and it is made of %q, which is not", b.Behind)
	}
	return unsupported{
		file: file, detail: fmt.Sprintf("a %s block at line %d: %s", b.Kind, b.Line, side),
		what: "another backend configuration than its base (a backend, cloud, or state_store block of the root module that it adds, " +
			"removes, or changes, or a definition that such a block is made of): it would be applied to another state than the one that the " +
			"base branch and the coordinator are for",
	}
}

// workTree is the directory that tfbraid runs in, whose initialized backend
// is what it reads and writes the shared state through.
type workTree struct {
	repo, rootDir string
	tofu          bool
	logf          func(string, ...any)
}

// has checks that the root module of the work tree has the backend
// configuration want, which is that of the commit that what names. The engine
// itself refuses to work with a block that is not the one that was
// initialized, so the block stands for what init was run with, but for the
// arguments of -backend-config, which are in no file that tfbraid knows of.
//
// The error names nothing of either configuration. The log names the file.
func (w workTree) has(want []discover.Backend, what string) error {
	got, err := backendOf(w.repo, w.repo, w.rootDir, w.tofu)
	if bad := (unsupported{}); errors.As(err, &bad) {
		w.logf("the work tree: %v", bad)
		return errors.New("the backend configuration of the work tree in which tfbraid runs cannot be read. The log of the run names the file")
	} else if err != nil {
		return fmt.Errorf("read the backend configuration of the work tree: %w", err)
	}
	// A file that the job wrote, such as one with credentials, is of no commit.
	if err := discover.LeaveOut(got, want, w.tracks); err != nil {
		return err
	}
	b, added, differ := discover.OtherBackend(want, got)
	if !differ {
		return nil
	}
	side := "the work tree has it, and the commit does not have the same"
	if !added {
		side = "the commit has it, and the work tree does not"
	}
	if b.Behind != "" {
		side = fmt.Sprintf("the block is the same, and it is made of %q (%q), which is not", b.Behind, b.BehindFile)
	}
	w.logf("the backend configuration of the work tree is not that of %s: a %s block in %q, line %d: %s", what, b.Kind, b.File, b.Line, side)
	return otherBackendError{what}
}

// tracks reports whether git has a file of the work tree, or one below it, in a
// submodule as well.
func (w workTree) tracks(file string) (bool, error) {
	out, err := git(context.Background(), w.repo, "ls-files", "-z", "--recurse-submodules", "--", ":(top,literal)"+file)
	return out != "", err
}

// otherBackendError says that the work tree has another backend configuration
// than a commit.
type otherBackendError struct{ what string }

func (e otherBackendError) Error() string {
	return "the work tree in which tfbraid runs has another backend configuration than " + e.what +
		": it would read and write another state. Check out the base branch, or a commit with the same backend configuration, " +
		"and run init there again. A job that completes a file of the repository before init changes the block: " +
		"leave the argument out of the block and give it to init with -backend-config, " +
		"or have the job write the whole block into a file that git does not track"
}

// inputHint is what else helps where a command takes inputs.
const inputHint = ". A file that git does not track, and that the backend is made of, has to be an input " +
	"(-input, or \"inputs\" in the configuration file), so that the commit is taken with it"

// backendAt reads the backend configuration of the root module at a commit,
// with the given inputs of the work tree dir in place. It makes a checkout in
// the directory in for that. A job that lands need not have checked out the
// submodules: without them, the files of the repository itself are read. Nor
// need it reach the server of Git LFS: its files are pointers here. Where a
// backend is made of one, the work tree that has the content differs, which is
// the safe side.
func (w workTree) backendAt(ctx context.Context, commit, dir string, inputs []string, in string) ([]discover.Backend, error) {
	checkout := filepath.Join(in, "whole")
	if whole := extractTree(ctx, w.repo, commit, checkout, parts{submodules: true, leave: allPointers}); whole != nil {
		checkout = filepath.Join(in, "own")
		if err := extractTree(ctx, w.repo, commit, checkout, parts{leave: allPointers}); err != nil {
			return nil, err
		}
		w.logf("the commit is read without its submodules: %v", whole)
	}
	// The inputs are written there: not through a link of the commit.
	if err := linkedRoot(checkout, w.rootDir); err != nil {
		return nil, err
	}
	if err := copyInputs(dir, filepath.Join(checkout, w.rootDir), inputs); err != nil {
		return nil, err
	}
	return backendOf(w.repo, checkout, w.rootDir, w.tofu)
}

// hasCommit checks that the work tree has the backend configuration of a
// commit, for a landing. recorded are the inputs that the transaction was
// planned with. A landing needs none and names none, so one that is not
// there, or that git tracks by now, is left out.
func (w workTree) hasCommit(ctx context.Context, commit, dir string, recorded []string) error {
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return err
	}
	defer removeWorkspace(tmp, w.logf)
	var inputs []string
	for _, p := range recorded {
		if files, err := findInputs(ctx, dir, []string{p}); err == nil {
			inputs = union(inputs, files)
		}
	}
	want, err := w.backendAt(ctx, commit, dir, inputs, filepath.Join(tmp, "commit"))
	if err != nil {
		return fmt.Errorf("read the backend configuration of the commit to land with: %w", err)
	}
	if err := w.has(want, "the commit to land with"); err != nil {
		return fmt.Errorf("%w. The inputs that the transaction recorded are taken into account; there is no option for others", err)
	}
	return nil
}

// hasStateOf checks, before recover does anything, that the work tree is on
// the state that the transaction was applied to. applied is the backend
// configuration of the commits of the transaction, and base a commit of the
// base branch, if the user named one.
//
// The state must have the lineage that the transaction recorded, if it
// recorded one. That is not enough: a copy of a state has the same lineage.
// So the work tree must have the backend configuration of the transaction as
// well. Where the state was moved to another backend since, it cannot, and
// nothing in a work tree tells such a move from a change that points at a
// copy. Then a person has to say which commit is the base branch, and the
// work tree must have the backend of that one. With a base named, that is
// asked in every case: a checkout from before a move is found by it.
//
// One case is refused all the same: the transaction is of a version that let
// a change bring another backend, and the base has the backend from before
// that change. The state there is not where the change went.
func (w workTree) hasStateOf(ctx context.Context, tx registry.Tx, applied []discover.Backend, base string, shared *engine.Dir, inputs []string, tmp string) error {
	want, what := applied, "the commit that transaction "+tx.ID+" applied"
	if base != "" {
		id, err := config.ResolveCommit(ctx, w.repo, base)
		if err != nil {
			return fmt.Errorf("-base: %w", err)
		}
		here, err := w.backendAt(ctx, id, shared.Path, inputs, filepath.Join(tmp, "named-base"))
		if err != nil {
			return fmt.Errorf("read the backend configuration of the base commit: %w", err)
		}
		want, what = here, "the base commit"
	}
	if err := w.has(want, what); errors.As(err, new(otherBackendError)) && base == "" {
		return fmt.Errorf("%w%s. If the state was moved to another backend since, "+
			"run recover in a checkout of the base branch and name that with -base", err, inputHint)
	} else if err != nil {
		return err
	}
	data, err := pullState(ctx, shared)
	if err != nil {
		return fmt.Errorf("read the state (is the directory initialized?): %w", err)
	}
	var is struct {
		Serial  int64
		Lineage string
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &is); err != nil {
			return fmt.Errorf("decode the state: %w", err)
		}
	}
	if tx.Lineage != "" && is.Lineage != tx.Lineage {
		return errors.New("the state that this work tree reads is not the one that the transaction was applied to: it has another lineage, or there is none")
	}
	if _, _, moved := discover.OtherBackend(applied, want); !moved {
		return nil
	}
	before, err := w.backendAt(ctx, tx.BaseSHA, shared.Path, inputs, filepath.Join(tmp, "before"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the backend configuration of the commit that the transaction was planned on: %w", err)
	}
	if _, _, differ := discover.OtherBackend(before, want); err == nil && !differ {
		return errors.New("the change of the transaction brought a backend of its own, and its state is there: run recover in a checkout of that change, without -base")
	}
	if tx.Lineage == "" || is.Serial < tx.BaseSerial {
		return errors.New("the state that this work tree reads is not known to be the one that the transaction was applied to, moved to another backend: " +
			"the transaction recorded no lineage, or the state is older than the one that it was planned on")
	}
	w.logf("transaction %s was applied with another backend configuration than the base commit has. "+
		"Going on with the state of the base commit, which has the same lineage", tx.ID)
	return nil
}

// warnOfInitArguments warns of a change of a file that looks like one for
// init -backend-config. What init was given is in no block, so a job that
// takes it from the checkout lets the change say which state is used, and
// nothing here can compare it (DESIGN.md 13.7).
func warnOfInitArguments(files []string, logf func(string, ...any)) {
	for _, file := range files {
		name := strings.ToLower(path.Base(file))
		ext := path.Ext(name)
		if ext == ".tfbackend" || strings.Contains(name, "backend") && (ext == ".hcl" || ext == ".tfvars" || ext == ".conf" || ext == ".config") {
			logf("warning: the change touches %q, which looks like a file of arguments for init -backend-config. tfbraid does not see what init was given: "+
				"if the job gave it this file from the checkout, the change says which state is used. Take such a file from the base branch", file)
		}
	}
}
