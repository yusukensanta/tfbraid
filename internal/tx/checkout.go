package tx

import (
	"context"
	"path/filepath"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// staging makes the checkout of a commit in which an engine then works, with
// every check that stands before one does (DESIGN.md 13.7). A plan and an
// apply make one for each side, a rollback as well, reconcile one of the base
// branch, recover one of what was applied, and a plan, reconcile, and recover
// further ones of earlier configurations. The steps and their order are
// written once, here, so that a check which one of them gets, all of them have.
//
// One reader looks at a checkout between stage and load: an earlier
// configuration whose modules are all in the repository is compared without an
// init (lookBack.checkout), and nothing is planned or run in it.
type staging struct {
	opt           PlanOptions // the log, and what is left of Git LFS
	repo, rootDir string
	tofu          bool
	// from is where the inputs are, by their path in the root module.
	from   string
	inputs []string
	// pointersFirst looks for a pointer of Git LFS that the configuration reads
	// before init as well, when only the root module is known. Recover asks for
	// it: what it can refuse, it refuses before it takes the transaction over,
	// which it does before init. For the others the look after init is enough.
	pointersFirst bool
}

// stagingStep is a step of stage or of load. Recover says in other words what
// is left to do, by the step that ended with an error.
type stagingStep int

const (
	stepFiles     stagingStep = iota // the files of the commit, with what filters of git make of them
	stepRoot                         // stagedRoot
	stepInputs                       // copyInputs
	stepSupported                    // supported
	stepPointers                     // readsPointer
	stepConverted                    // conversions.configuration
)

// staged is a checkout that stage made.
type staged struct {
	converted conversions
	lineEnds  []string
	step      stagingStep // the one that ended with an error, if there is one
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
	return made, made.converted.configuration(checkout, s.rootDir)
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
