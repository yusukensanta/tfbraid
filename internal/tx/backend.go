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

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// backendOf reads which backend configuration a root module has. A block that
// cannot be read is unsupported: nothing could be compared with it.
func backendOf(checkout, rootDir string, tofu bool) ([]discover.Backend, error) {
	blocks, err := discover.Backends(checkout, rootDir, tofu)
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
	return unsupported{
		file: path.Join(filepath.ToSlash(rootDir), b.File), detail: fmt.Sprintf("a %s block at line %d: %s", b.Kind, b.Line, side),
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
	got, err := backendOf(w.repo, w.rootDir, w.tofu)
	if bad := (unsupported{}); errors.As(err, &bad) {
		w.logf("the work tree: %s", bad.logLine())
		return errors.New("the backend configuration of the work tree in which tfbraid runs cannot be read. The log of the run names the file")
	} else if err != nil {
		return fmt.Errorf("read the backend configuration of the work tree: %w", err)
	}
	b, added, differ := discover.OtherBackend(want, got)
	if !differ {
		return nil
	}
	side := "the work tree has it, and the commit does not have the same"
	if !added {
		side = "the commit has it, and the work tree does not"
	}
	w.logf("the backend configuration of the work tree is not that of %s: a %s block in %q, line %d: %s", what, b.Kind, b.File, b.Line, side)
	return otherBackendError{what}
}

// otherBackendError says that the work tree has another backend configuration
// than a commit.
type otherBackendError struct{ what string }

func (e otherBackendError) Error() string {
	return "the work tree in which tfbraid runs has another backend configuration than " + e.what +
		": it would read and write another state. Check out the base branch, or a commit with the same backend configuration, " +
		"and run init there again. A file with the backend that git does not track, such as one that the job writes, " +
		"has to be an input (-input, or \"inputs\" in the configuration file), so that the commit is taken with it"
}

// backendAt reads the backend configuration of the root module at a commit,
// with the given inputs of the work tree dir in place. It makes the checkout
// checkout for that, without submodules.
func (w workTree) backendAt(ctx context.Context, commit, dir string, inputs []string, checkout string) ([]discover.Backend, error) {
	if err := extractTree(ctx, w.repo, commit, checkout, false); err != nil {
		return nil, err
	}
	// The inputs are written there: not through a link of the commit.
	if err := linkedRoot(checkout, w.rootDir); err != nil {
		return nil, err
	}
	if err := copyInputs(dir, filepath.Join(checkout, w.rootDir), inputs); err != nil {
		return nil, err
	}
	return backendOf(checkout, w.rootDir, w.tofu)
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
	return w.has(want, "the commit to land with")
}

// hasStateOf checks, before recover does anything, that the work tree is on
// the state that the transaction was applied to. applied is the backend
// configuration of the commits of the transaction.
//
// The usual case is that the work tree has it. It need not: the state can have
// been moved to another backend since, and the transaction must be
// recoverable there, not in what the old backend still has. Then the work
// tree must have the backend configuration of the commit that is checked out,
// and the state must be the one that the transaction was planned on, by its
// lineage, which a migration keeps, and no older. Without a lineage in the
// log, nothing can show that.
//
// One case is refused all the same: the transaction is of a version that let
// a change bring another backend, and the work tree has the backend from
// before that change. The state there can have the lineage too, if the one of
// the change began as a copy of it, and it is not where the change went.
func (w workTree) hasStateOf(ctx context.Context, tx registry.Tx, applied []discover.Backend, shared *engine.Dir, inputs []string, tmp string) error {
	err := w.has(applied, "the commit that transaction "+tx.ID+" applied")
	if !errors.As(err, new(otherBackendError)) {
		return err
	}
	here, headErr := w.backendAt(ctx, "HEAD", shared.Path, inputs, filepath.Join(tmp, "checked-out"))
	if headErr != nil {
		w.logf("the backend configuration of the commit that is checked out: %v", headErr)
		return err
	}
	if headErr := w.has(here, "the commit that is checked out"); headErr != nil {
		return headErr
	}
	before, baseErr := w.backendAt(ctx, tx.BaseSHA, shared.Path, inputs, filepath.Join(tmp, "before"))
	if baseErr != nil && !errors.Is(baseErr, fs.ErrNotExist) {
		w.logf("the backend configuration of the base commit of transaction %s: %v", tx.ID, baseErr)
		return err
	}
	if _, _, differ := discover.OtherBackend(before, here); baseErr == nil && !differ {
		return fmt.Errorf("%w. The change of the transaction brought a backend of its own, and its state is there", err)
	}
	data, pullErr := pullState(ctx, shared)
	if pullErr != nil {
		return fmt.Errorf("read the state (is the directory initialized?): %w", pullErr)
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
	if tx.Lineage == "" || is.Lineage != tx.Lineage || is.Serial < tx.BaseSerial {
		return fmt.Errorf("%w. The state that this work tree reads is not known to be the one that the transaction was applied to, moved to another backend: "+
			"it has another lineage, or it is older", err)
	}
	w.logf("warning: transaction %s was applied with another backend configuration than the one that is checked out. "+
		"Going on with the state of this work tree: it has the lineage of the state that the transaction was applied to, so it is taken for that state, moved here", tx.ID)
	return nil
}
