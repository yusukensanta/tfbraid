package tx

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file is about an engine that could not write its state (DESIGN.md
// 13.7, "An engine that could not write its state").

// erroredFile is where an engine leaves its state when it cannot write it to
// the backend: in the directory that it runs in. The name is one that a
// commit and an input must not have (config.ReservedName).
const erroredFile = "errored.tfstate"

// engineApply applies the plan in the private workspace. A file under the
// name of the one for errors, which something that planning ran can have
// left, goes first: afterwards it is the one of this engine, or there is none.
func (p *prepared) engineApply(ctx context.Context, logf func(string, ...any), event func(engine.ApplyEvent)) error {
	dir, err := os.OpenRoot(p.head.Path)
	if err != nil {
		return err
	}
	err = dir.RemoveAll(erroredFile)
	if err = errors.Join(err, dir.Close()); err != nil {
		return err
	}
	head := p.head.Warning(func(what string) { logf("warning: %s", what) })
	return head.Apply(ctx, p.planFile, event)
}

// engineState is what the engine of an apply left as its state.
type engineState struct {
	data []byte
	// unwritten: the engine could not write its state where it belongs.
	// Whatever else is known, the apply is left to recover.
	unwritten bool
	// lost: nor is there a file with all that the engine knew. data is then a
	// state from before the end of the apply, which can lack anything that
	// the engine did.
	lost bool
}

// leftState reads the state that the engine left when it ended with applyErr.
//
// An engine that fails to write its state writes it to erroredFile, at its
// very end and from its memory, so that file has everything that the engine
// knew, and it wins over the state file, which has what an earlier write
// left: nothing of this apply, a part of it, or half a file. The serial does
// not tell which is later: both can have the same. The file must be whole and
// of the lineage of the state that the apply began with; the first state of
// all has no lineage before it. And the engine must say that it could not
// save its state: something else that ran during the apply can have made the
// file.
//
// If one of these is missing, or if the engine says that it could not write that file
// either, everything that the engine did not confirm is in doubt. What
// stands for its state is then the state file, or, if that cannot be read,
// the private state from before the apply.
func (p *prepared) leftState(applyErr error) (engineState, error) {
	ours, err := os.ReadFile(p.headState)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if applyErr == nil {
		return engineState{data: ours}, err
	}
	var failed *engine.Error
	known := errors.As(applyErr, &failed)
	dumped, said := known && failed.StateDumped, known && failed.NotSaved()
	errored, there := readErrored(p.head.Path)
	switch {
	case !there && !said:
		return engineState{data: ours}, err
	case said && !dumped && wholeState(errored, p.lineage):
		return engineState{data: errored, unwritten: true}, nil
	case err != nil || !wholeState(ours, p.lineage):
		ours = p.private
	}
	return engineState{data: ours, unwritten: true, lost: true}, nil
}

// readErrored reads the file for errors in the root module of a private
// workspace, and says whether there is anything under its name. It has no
// content if it cannot be read, or if it is anything but a regular file: a
// link leads elsewhere, and reading a pipe can wait for ever.
func readErrored(root string) (data []byte, there bool) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, false
	}
	defer dir.Close()
	info, err := dir.Lstat(erroredFile)
	if err != nil {
		return nil, !errors.Is(err, fs.ErrNotExist)
	}
	if !info.Mode().IsRegular() {
		return nil, true
	}
	data, _ = dir.ReadFile(erroredFile)
	return data, true
}

// wholeState reports whether data is a state that can be read to its end and
// that has the lineage, if there is one to compare.
func wholeState(data []byte, lineage string) bool {
	var header struct{ Lineage string }
	if len(data) == 0 || json.Unmarshal(data, &header) != nil {
		return false
	}
	_, err := state.Addresses(data)
	return err == nil && (lineage == "" || header.Lineage == lineage)
}
