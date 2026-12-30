package tx

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// staging makes the checkout of a commit in which an engine then works, with
// every check that stands before one does (DESIGN.md 13.7). A plan and an
// apply make one for each side, a rollback as well, reconcile one of the base
// branch, recover one of what was applied, and a plan, reconcile, and recover
// further ones of earlier configurations. The steps and their order are
// written once, here, so that a check which one of them gets, all of them have.
//
// One reader looks at a checkout between stage and start: an earlier
// configuration whose modules are all in the repository is compared without an
// init (lookBack.checkout), and nothing is planned or run in it.
type staging struct {
	opt           PlanOptions // the log, and what is left of Git LFS
	repo, rootDir string
	tofu          bool
	// apart runs the engines of the checkouts apart from the job, if it is not
	// nil.
	apart *isolate.Settings
	// from is where the inputs are, by their path in the root module.
	from   string
	inputs []string
	// pointersFirst looks for a pointer of Git LFS that the configuration reads
	// before init as well, when only the root module is known. Recover asks for
	// it: what it can refuse, it refuses before it takes the transaction over,
	// which it does before init. For the others the look after init is enough.
	pointersFirst bool
}

// stagingStep is a step of stage or of start. Recover says in other words what
// is left to do, by the step that ended with an error.
type stagingStep int

const (
	stepFiles     stagingStep = iota // the files of the commit, with what filters of git make of them
	stepRoot                         // stagedRoot
	stepInputs                       // copyInputs
	stepSupported                    // supported
	stepPointers                     // readsPointer
	stepConverted                    // conversions.configuration
	stepBackend                      // backendOf
	stepInit                         // privateApart
)

// staged is a checkout that stage made.
type staged struct {
	converted conversions
	lineEnds  []string
	// backend is the backend configuration of the root module, which says
	// where the state of this configuration is kept.
	backend []discover.Backend
	step    stagingStep // the one that ended with an error, if there is one
}

// stage makes the checkout of a tree, with every check that comes before init.
// what names the tree in the log. A root module that the tree does not have
// is an error that is fs.ErrNotExist, of stepRoot.
func (s staging) stage(ctx context.Context, tree, checkout, what string) (made staged, err error) {
	if made.converted, made.lineEnds, err = s.opt.extractWithLineEnds(ctx, s.repo, tree, checkout, what); err != nil {
		return made, err
	}
	// Before anything but the commit is written there.
	made.step = stepRoot
	if err := stagedRoot(checkout, s.rootDir); err != nil {
		return made, err
	}
	made.step = stepInputs
	if err := copyInputs(s.from, filepath.Join(checkout, s.rootDir), s.inputs); err != nil {
		return made, err
	}
	made.step = stepSupported
	if err := supported(checkout, s.rootDir, s.tofu); err != nil {
		return made, err
	}
	if s.pointersFirst {
		made.step = stepPointers
		if _, err := readsPointer(checkout, s.rootDir, s.tofu); err != nil {
			return made, err
		}
	}
	made.step = stepConverted
	if err := made.converted.configuration(checkout, s.rootDir); err != nil {
		return made, err
	}
	// Last, and of every checkout: a block that cannot be read is refused
	// before an engine reads it.
	made.step = stepBackend
	made.backend, err = backendOf(s.repo, checkout, s.rootDir, s.tofu)
	return made, err
}

// started is a checkout that start made a private workspace.
type started struct {
	dir     *engine.Dir
	strange []string // providers that only the state needs (selections.provide)
	config  discover.Config
	step    stagingStep // the one that ended with an error, if there is one
}

// start makes a checkout of stage a private workspace that begins with the
// given state (privateApart), and reads its configuration when init has
// brought the modules (load). The engine has run nothing but init then. With
// an error of load, the private workspace is made: the step says which it was.
func (s staging) start(ctx context.Context, binary, checkout string, converted conversions, workspace string, state []byte, from selections) (out started, err error) {
	var alone *engine.Isolated
	if s.apart != nil {
		alone = &engine.Isolated{Settings: s.apart, Tree: checkout}
	}
	out.step = stepInit
	if out.dir, out.strange, err = privateApart(ctx, alone, binary, filepath.Join(checkout, s.rootDir), workspace, state, from); err != nil {
		return out, err
	}
	out.config, out.step, err = s.load(checkout, converted)
	return out, err
}

// load reads the configuration of a checkout after init, which has brought the
// modules and has run nothing of them, with every check that comes before
// something of a module runs.
func (s staging) load(checkout string, converted conversions) (discover.Config, stagingStep, error) {
	cfg, err := readsPointer(checkout, s.rootDir, s.tofu)
	if err != nil {
		return nil, stepPointers, err
	}
	return cfg, stepConverted, converted.configuration(checkout, modules(cfg)...)
}

// sharedState is the shared state as a command read it, which its private
// workspaces start from, with what the state says of itself.
type sharedState struct {
	data    []byte // empty for no state
	serial  int64
	lineage string
}

// readShared reads the shared state through the work tree, for a command that
// plans on it. A state of a format that tfbraid does not read is refused with
// a finding, and one that is not the state that the coordinator is for, by
// the transactions of reg, with an error (checkLineage).
func readShared(ctx context.Context, shared *engine.Dir, reg registry.Registry) (s sharedState, refused *report.Finding, err error) {
	if s.data, err = pullState(ctx, shared); err != nil {
		return s, nil, fmt.Errorf("read the state (is the directory initialized?): %w", err)
	}
	var header struct {
		Version int
		Serial  int64
		Lineage string
	}
	if len(s.data) > 0 {
		if err := json.Unmarshal(s.data, &header); err != nil {
			return s, nil, fmt.Errorf("decode the state: %w", err)
		}
		if header.Version != 4 {
			f := unsupportedState(fmt.Sprintf("State format version %d is not supported.", header.Version))
			return s, &f, nil
		}
	}
	s.serial, s.lineage = header.Serial, header.Lineage
	// Reserving asks again: a transaction can have registered since.
	return s, nil, checkLineage(reg, header.Lineage)
}

// readsPointer refuses a configuration that reads a pointer of Git LFS in the
// checkout. Modules count once init has recorded them.
func readsPointer(checkout, rootDir string, tofu bool) (discover.Config, error) {
	cfg, err := discover.Load(checkout, rootDir, tofu)
	if err != nil {
		return nil, err
	}
	if file := lfsPointerRead(checkout, cfg); file != "" {
		return nil, unsupported{file: file, what: pointerRead}
	}
	return cfg, nil
}
