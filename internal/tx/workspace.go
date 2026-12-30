package tx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/regular"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// What a private workspace has in its root module beside the files of the
// commit (DESIGN.md 13.7). tfbraid writes the override file and the state;
// the engine writes the rest. A commit must not put anything in their place:
// a link there would send a state, with its secrets, out of the workspace, and
// a file would be taken for what tfbraid or the engine left.
const (
	overrideFile = "tfbraid_override.tf"
	override     = "terraform {\n  backend \"local\" {}\n}\n"
	stateFile    = "terraform.tfstate"
	stateDir     = "terraform.tfstate.d"
	dataDir      = ".terraform"
	lockFile     = ".terraform.lock.hcl"
)

// unsupported is the error of a configuration that tfbraid cannot work with:
// what it uses, in tfbraid's own words, and the file of the repository that
// has it, if one file does. The file is a name from the change. A report
// gives it as a key and never in a message (DESIGN.md 13.10).
//
// detail is for the log of the run, where a person looks who wants to check
// the refusal against the commit: which block, where a link points. It can
// hold text of the change, and is in no report.
//
// fix is what a person can do about it, in whole sentences of tfbraid's own.
type unsupported struct{ what, file, detail, fix string }

// Error is what the log of the run says of the refusal. The name of the file
// is quoted: a commit chose it.
func (u unsupported) Error() string {
	line := "not supported: " + u.what
	if u.file != "" {
		line += ": " + strconv.Quote(u.file)
	}
	if u.detail != "" {
		line += " (" + u.detail + ")"
	}
	if u.fix != "" {
		line += ". " + u.fix
	}
	return line
}

// Brief is the text for a report, where an error has the refusal in it.
func (u unsupported) Brief() string {
	text := "not supported: " + u.what
	if u.file != "" {
		text += " " + errtext.Named
	}
	if u.fix != "" {
		text += ". " + u.fix
	}
	return text
}

// askHuman is the next action of a finding that no command ends: a person
// changes the repository, the job, or a setting, and decides which.
func askHuman() []report.Action { return []report.Action{{Action: "ask_human"}} }

// finding is the finding of a command that refuses the configuration. No
// program should go on by itself: what helps is a change of the repository
// or of the job, which the message says.
func (u unsupported) finding() report.Finding {
	f := report.Finding{
		Code: "UNSUPPORTED", Blocking: true, NextActions: askHuman(),
		Message: "The configuration uses " + u.what + ", which tfbraid does not support.",
	}
	if u.file != "" {
		f.Keys = []report.Key{{Key: string(footprint.File(u.file)), Mode: string(footprint.Read)}}
		f.Message += " The key names the file."
	}
	if u.fix != "" {
		f.Message += " " + u.fix
	}
	return f
}

// stagedRoot checks the root module of a checkout before anything but the
// files of the commit is written there. It returns an error that says what is
// not supported if
//   - the directory, or one above it, is a symbolic link in the commit: what
//     tfbraid and the engine write would go where the link points;
//   - it has an entry under a name that a private workspace makes itself
//     (config.ReservedName), whatever the entry is: a file, a directory, or
//     a link;
//   - the lock file of the providers, which a commit may have and init
//     rewrites, is anything but a regular file.
//
// A root module that the commit does not have is an error that is
// fs.ErrNotExist.
func stagedRoot(checkout, rootDir string) error {
	if err := linkedRoot(checkout, rootDir); err != nil {
		return err
	}
	dir := filepath.Join(checkout, rootDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		file := path.Join(filepath.ToSlash(rootDir), e.Name())
		switch {
		case config.ReservedName(e.Name()):
			return unsupported{file: file, detail: entryKind(dir, e), what: "a name in the root module that a private workspace needs for itself " +
				"(the state with its backup, lock, and directory of workspaces, .terraform, and the override file of tfbraid): " +
				"a commit must not have a file, a directory, or a link there"}
		case strings.EqualFold(e.Name(), lockFile) && !e.Type().IsRegular():
			return unsupported{file: file, detail: entryKind(dir, e), what: "a lock file of the providers that is not a regular file: init writes to it"}
		}
	}
	return nil
}

// linkedRoot refuses a root module that is a symbolic link in the checkout,
// or that is reached through one.
func linkedRoot(checkout, rootDir string) error {
	dir := checkout
	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Clean(rootDir)), "/") {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		switch {
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			link, _ := filepath.Rel(checkout, dir)
			target, _ := os.Readlink(dir)
			return unsupported{
				file: filepath.ToSlash(link), detail: "the link points to " + strconv.Quote(target),
				what: "a root module whose directory, or a directory above it, is a symbolic link in the commit",
			}
		case !info.IsDir():
			return fmt.Errorf("%s is not a directory in the commit", rootDir)
		}
	}
	return nil
}

// entryKind says what an entry of a directory is, for the log: a file, a
// directory, or a link and where it points.
func entryKind(dir string, e fs.DirEntry) string {
	switch {
	case e.Type()&fs.ModeSymlink != 0:
		target, _ := os.Readlink(filepath.Join(dir, e.Name()))
		return "a symbolic link to " + strconv.Quote(target)
	case e.IsDir():
		return "a directory"
	}
	return "a file"
}

// supported checks the configuration of a staged root module, with its inputs
// in place and before init: what tfbraid cannot work with (discover.Unsupported),
// and an override file that would take the backend of the private workspace
// away from it (discover.StateOverride). The error says what is not supported.
func supported(checkout, rootDir string, tofu bool) error {
	why, err := discover.Unsupported(checkout, rootDir, tofu)
	if err != nil {
		return err
	}
	if why != "" {
		return unsupported{what: why}
	}
	file, block, err := discover.StateOverride(filepath.Join(checkout, rootDir))
	if err != nil {
		return err
	}
	if file != "" {
		return unsupported{file: path.Join(filepath.ToSlash(rootDir), file), detail: block, what: "an override file that says where the state is kept " +
			"(a backend, cloud, or state_store block): tfbraid gives a private workspace its backend by an override file of its own, " +
			"and this one would take it away again"}
	}
	return nil
}

// writeNew writes a file that must not be there yet, below dir and nowhere
// else: nothing is replaced, and a link under the name is not followed. That
// holds for the directories on the way as well, which a root keeps inside dir.
func writeNew(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// stateName returns where the local backend of a private workspace keeps the
// state, relative to the root module and with slashes.
func stateName(workspace string) string {
	if workspace != "default" {
		return path.Join(stateDir, workspace, stateFile)
	}
	return stateFile
}

// replaceState writes the state of the private workspace in root anew. The
// engine has run there by then, so the file can exist. It is replaced by a
// new file and not written in place: whatever is under the name, a link
// included, goes and is not followed.
func replaceState(root, workspace string, data []byte) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return replaceFile(dir, stateName(workspace), data)
}

// removeState takes the state of the private workspace in root away, as
// replaceState writes it: what is under the name goes, and is not followed.
func removeState(root, workspace string) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Remove(stateName(workspace)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// replaceFile puts a new file in the place of what is under the name, below
// dir, and does not write through it.
func replaceFile(dir *os.Root, name string, data []byte) error {
	fresh := name + ".tfbraid"
	if err := dir.Remove(fresh); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeNew(dir, fresh, data); err != nil {
		return err
	}
	return dir.Rename(fresh, name)
}

// ownBackend checks, after init and before anything is planned, that the
// private workspace keeps its state in the local backend that tfbraid gave it,
// at the place that statePath names: the record of the backend that init
// wrote must say so. It is the second line behind supported, for whatever
// makes an engine choose another backend that the first did not think of.
//
// All four of the engines' forms of the record have the backend as type and
// configuration. The local backend without arguments has every argument null.
func ownBackend(dir *os.Root) error {
	const record = dataDir + "/terraform.tfstate"
	refuse := func(why string) error {
		return fmt.Errorf("the private workspace is not on the local backend that tfbraid gave it: %s. "+
			"Nothing was planned or applied. Something in the configuration or in the environment chooses another backend", why)
	}
	data, err := regular.Read(dir, record)
	if err != nil {
		return refuse("init left no record of the backend (" + record + ")")
	}
	var got struct {
		Backend *struct {
			Type   string
			Config map[string]json.RawMessage
		}
		StateStore json.RawMessage `json:"state_store"`
		Remote     json.RawMessage
	}
	if err := json.Unmarshal(data, &got); err != nil {
		return refuse("the record of the backend that init left cannot be read")
	}
	null := func(v json.RawMessage) bool { return len(v) == 0 || string(v) == "null" }
	switch {
	case got.Backend == nil || !null(got.StateStore) || !null(got.Remote):
		return refuse("init recorded no backend, or a state store")
	case got.Backend.Type != "local":
		return refuse("init recorded a backend of another type")
	}
	for _, v := range got.Backend.Config {
		if !null(v) {
			return refuse("init recorded a local backend with arguments, which keeps the state elsewhere")
		}
	}
	return nil
}
