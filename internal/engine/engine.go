// Package engine runs Terraform or OpenTofu and reads what they report.
//
// It does not use hashicorp/terraform-exec, which only accepts Terraform.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-version"
	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/isolate"
)

// Kind is the program behind a binary.
type Kind string

const (
	Terraform Kind = "terraform"
	OpenTofu  Kind = "opentofu"
)

// Versions from oldest to newestTested are supported (DESIGN.md 13.6). CI runs
// the contract tests on oldest and on the three newest minors.
var (
	oldest       = version.Must(version.NewVersion("1.6.0"))
	newestTested = map[Kind]*version.Version{
		Terraform: version.Must(version.NewVersion("1.17")),
		OpenTofu:  version.Must(version.NewVersion("1.13")),
	}
)

// lockTimeout makes commands wait for the state lock. Transactions take it
// only for a push, so the wait is short.
const lockTimeout = "-lock-timeout=5m"

// ErrUnsupported means that the binary is too old or not an engine we know.
var ErrUnsupported = errors.New("unsupported engine")

// How long an interrupted command may take to stop. An apply finishes the
// operations that are under way; cutting those off would leave objects that
// nothing records.
const stopTime = 30 * time.Second

// ApplyStopTime is that time for an apply, and how long the output of an
// apply that has ended is waited for (ErrOutputCut). It is a variable so that
// a test of what follows a cut output does not wait for an hour.
var ApplyStopTime = time.Hour

// Dir is a root module directory together with the engine that runs in it.
type Dir struct {
	Path    string
	Kind    Kind
	Version *version.Version

	binary string
	env    []string
	// apply is set for the apply of a plan. Its engine gets a process group
	// of its own (ownGroup), and every interrupt after the first is passed on
	// to it.
	apply *applyRun
	warn  func(string)
	// isolated runs every command apart from the job (package isolate), and
	// seen is what of the private workspaces its engine sees.
	isolated *isolate.Settings
	seen     []isolate.Bind
}

// Isolated is how and with what an engine is run apart from the job.
type Isolated struct {
	Settings *isolate.Settings
	// Tree is the directory that the engine may write to: the checkout that
	// the root module is in.
	Tree string
}

// applyRun is what is known of an apply while it runs.
type applyRun struct {
	// interrupted: the engine is being told to stop, or it says that it was.
	interrupted atomic.Bool
}

// Warning returns a copy of d that calls warn with what a person should know
// about a command that goes on. The words are tfbraid's own.
func (d *Dir) Warning(warn func(string)) *Dir {
	c := *d
	c.warn = warn
	return &c
}

// Open finds out what binary is. It asks in the directory itself, because
// version managers choose the version by directory. Variables in env, written
// as NAME=value, are added to the environment of every command. Open fails, as
// every command after it would, if the environment gives the engine options
// that tfbraid does not allow, or that contradict each other: see checkArgs and
// planValues.
func Open(ctx context.Context, binary, path string, env ...string) (*Dir, error) {
	return OpenIsolated(ctx, binary, path, nil, env...)
}

// OpenIsolated is Open for an engine that is run apart, from its first
// command on. Without settings it is Open.
func OpenIsolated(ctx context.Context, binary, path string, apart *Isolated, env ...string) (*Dir, error) {
	found, err := Find(binary)
	if err != nil {
		return nil, err
	}
	d := &Dir{Path: path, binary: found, env: env}
	if apart != nil {
		d.isolated, d.seen = apart.Settings, []isolate.Bind{{Path: apart.Tree, Write: true}}
	}
	// Not version -json: OpenTofu calls itself terraform there.
	out, err := d.run(ctx, "version")
	if err != nil {
		return nil, err
	}
	if d.Kind, d.Version, err = parseVersion(string(out)); err != nil {
		return nil, fmt.Errorf("%s: %w", found, err)
	}
	return d, nil
}

// Find returns the file that runs for binary, as an absolute path. A bare name
// is looked up in PATH, and a path is used as it is given.
//
// For a bare name, a file beside the one that PATH gives, with "-bin" added to
// the name, is preferred if it can be run. hashicorp/setup-terraform and
// opentofu/setup-opentofu install the engine under that name, by default, and
// put a wrapper script under the name of the engine. The wrapper copies what
// the engine prints into outputs of the workflow step, the state included,
// and changes exit codes: tfbraid must not read an engine through it.
func Find(binary string) (string, error) {
	found, err := exec.LookPath(binary)
	if err != nil {
		return "", err
	}
	if filepath.Base(binary) == binary {
		// LookPath looks at a name with a directory as it is, and checks
		// that the file can be run.
		if behind, err := exec.LookPath(filepath.Join(filepath.Dir(found), binary+"-bin")); err == nil {
			found = behind
		}
	}
	// A relative path would be looked up again from the module directory.
	return filepath.Abs(found)
}

var versionLine = regexp.MustCompile(`(?m)^(Terraform|OpenTofu) v(\S+)`)

func parseVersion(out string) (Kind, *version.Version, error) {
	m := versionLine.FindStringSubmatch(out)
	if m == nil {
		return "", nil, fmt.Errorf("%w: neither Terraform nor OpenTofu", ErrUnsupported)
	}
	v, err := version.NewVersion(m[2])
	if err != nil {
		return "", nil, err
	}
	if v.Core().LessThan(oldest) {
		return "", nil, fmt.Errorf("%w: %s %s is older than %s", ErrUnsupported, m[1], v, oldest)
	}
	return Kind(strings.ToLower(m[1])), v, nil
}

// With returns a copy of d whose commands get more environment variables.
func (d *Dir) With(env ...string) *Dir {
	c := *d
	c.env = slices.Concat(d.env, env)
	return &c
}

// showing returns a copy of d whose engine also sees a file, if it is run
// apart. Otherwise it sees everything anyway.
func (d *Dir) showing(file string, write bool) *Dir {
	c := *d
	c.seen = append(slices.Clone(d.seen), isolate.Bind{Path: file, Write: write})
	return &c
}

// Seeing returns a copy of d whose commands get more environment variables,
// and whose engine also sees a file that one of them names, if it is run apart.
func (d *Dir) Seeing(file string, env ...string) *Dir { return d.With(env...).showing(file, false) }

// Workspace returns the name of the selected workspace.
func (d *Dir) Workspace(ctx context.Context) (string, error) {
	out, err := d.run(ctx, "workspace", "show")
	return strings.TrimSpace(string(out)), err
}

// StatePull returns the state in the backend, which contains secrets. The
// result is empty if nothing was ever applied.
func (d *Dir) StatePull(ctx context.Context) ([]byte, error) {
	return d.run(ctx, "state", "pull")
}

// String returns, for example, "opentofu 1.13.11".
func (d *Dir) String() string { return string(d.Kind) + " " + d.Version.String() }

// Untested reports whether the engine is newer than any minor version that
// tfbraid was tested with.
func (d *Dir) Untested() bool {
	v, tested := d.Version.Segments(), newestTested[d.Kind].Segments()
	return slices.Compare(v[:2], tested[:2]) > 0
}

// Init installs the providers and modules.
func (d *Dir) Init(ctx context.Context) error {
	_, err := d.run(ctx, "init", "-no-color")
	return err
}

// InitProviders is Init in a directory where Init ran and that has its state
// since: it installs the providers that the state needs beside those of the
// configuration, and leaves the modules as they are. The backend is the one
// that Init recorded, so nothing is migrated. It is not told -backend=false,
// with which OpenTofu 1.13 does not look at the state.
func (d *Dir) InitProviders(ctx context.Context) error {
	_, err := d.run(ctx, "init", "-no-color", "-get=false")
	return err
}

// PlanOptions says what to plan.
type PlanOptions struct {
	// Refresh reads the real objects first. Otherwise the state is trusted.
	Refresh bool
	// Targets limits the plan to these addresses and what they depend on. Nil
	// plans everything. An empty list is an error, because the engine would
	// plan everything for it, too.
	Targets []string
}

// Plan writes a plan to the new file out. The plan contains secrets.
func (d *Dir) Plan(ctx context.Context, out string, opt PlanOptions) error {
	if opt.Targets != nil && len(opt.Targets) == 0 {
		return errors.New("plan: empty list of targets")
	}
	out, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	// The engine would create the file readable by everyone, but keeps the mode
	// of a file that exists.
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	args := []string{"-json", "-out=" + out, fmt.Sprintf("-refresh=%t", opt.Refresh), lockTimeout}
	for _, t := range opt.Targets {
		args = append(args, "-target="+t)
	}
	if _, err = d.showing(out, true).run(ctx, "plan", args...); err != nil {
		return err
	}
	return takePlan(f, out)
}

// ErrPlanReplaced is the error of a plan whose file is not the one that the
// engine was given to write.
var ErrPlanReplaced = errors.New("something that ran while the engine planned replaced the plan file: the plan is not used")

// takePlan puts a copy of what the engine wrote to f in the place of out,
// where f was. The engines write to the file that is there. Code that a plan
// runs, such as an external program, can put another file, a link, or a pipe
// under its name: so the content is read from the file that tfbraid made, and
// not by the name, and a plan whose file was replaced is no plan. The copy is
// a new file, to which nothing that ran holds a handle.
//
// This does not make the plan true. Code that runs beside the engine as the
// same user can write into the file itself, or into the engine
// (DESIGN.md 13.10).
func takePlan(f *os.File, out string) error {
	made, err := f.Stat()
	if err != nil {
		return err
	}
	there, err := os.Lstat(out)
	if err != nil || made.Size() == 0 || !os.SameFile(made, there) {
		return ErrPlanReplaced
	}
	fresh, err := os.CreateTemp(filepath.Dir(out), "plan-") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(fresh.Name()) // nothing, once it has its name
	_, err = io.Copy(fresh, io.NewSectionReader(f, 0, math.MaxInt64))
	if err := errors.Join(err, fresh.Close(), f.Close()); err != nil {
		return err
	}
	return os.Rename(fresh.Name(), out)
}

// Show reads a plan file.
func (d *Dir) Show(ctx context.Context, plan string) (*tfjson.Plan, error) {
	plan, err := filepath.Abs(plan)
	if err != nil {
		return nil, err
	}
	out, err := d.showing(plan, false).run(ctx, "show", "-json", plan)
	if err != nil {
		return nil, err
	}
	var p tfjson.Plan
	p.UseJSONNumber(true) // two large numbers must not become the same float64
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("decode plan: %w", err)
	}
	return &p, nil
}

// ApplyEvent reports the progress of one resource during an apply.
type ApplyEvent struct {
	Type    string // apply_start, apply_complete, or apply_errored
	Address string
	Action  string
	// IDKey and IDValue identify the object after apply_complete.
	IDKey, IDValue string
	// Interrupted says that the engine had been told to stop when this event
	// was read. The event itself can be from a moment before.
	Interrupted bool
}

// stopping is what the engines log, for machines, when they are told to stop
// and before they pass that on to the providers. Seen in this form with the
// versions that noAnswer names.
const stopping = "Stopping operation..."

// Apply applies a saved plan. It calls event, if not nil, as each resource
// starts and ends. When ctx is cancelled the engine is interrupted, finishes
// the operations under way, and Apply returns an error. The engine gets that
// interrupt once, also if it came from a terminal. From then on, each further
// interrupt that this process gets is passed on: that is how a person tells
// the engine not to finish what is under way (Error.Forced).
func (d *Dir) Apply(ctx context.Context, plan string, event func(ApplyEvent)) error {
	plan, err := filepath.Abs(plan)
	if err != nil {
		return err
	}
	applying, run := *d, &applyRun{}
	applying.apply = run
	_, err = applying.exec(ctx, ApplyStopTime, func(line []byte) {
		var m struct {
			Type    string
			Message string `json:"@message"`
			Hook    struct {
				Resource struct{ Addr string }
				Action   string
				IDKey    string `json:"id_key"`
				IDValue  string `json:"id_value"`
			}
		}
		if json.Unmarshal(line, &m) != nil {
			return
		}
		if m.Type == "log" && m.Message == stopping {
			// Also if the interrupt was not from tfbraid.
			run.interrupted.Store(true)
		}
		if event == nil || m.Hook.Resource.Addr == "" {
			return
		}
		switch m.Type { // not apply_progress, which only says that time passes
		case "apply_start", "apply_complete", "apply_errored":
			event(ApplyEvent{m.Type, m.Hook.Resource.Addr, m.Hook.Action, m.Hook.IDKey, m.Hook.IDValue, run.interrupted.Load()})
		}
	}, "apply", "-json", lockTimeout, plan)
	var failed *Error
	if errors.As(err, &failed) && !run.interrupted.Load() {
		failed.Halted = failed.says(halted)
	}
	return err
}

// Refresh reads the real objects at the given addresses and writes what it
// finds to the state. It changes no real object. It gets the values of variables
// that the environment gives a plan (planValues).
func (d *Dir) Refresh(ctx context.Context, targets []string) error {
	if len(targets) == 0 {
		return errors.New("refresh: empty list of targets")
	}
	args := []string{"-refresh-only", "-auto-approve", "-json", lockTimeout}
	for _, t := range targets {
		args = append(args, "-target="+t)
	}
	_, err := d.reading("apply").run(ctx, "apply", args...)
	return err
}

// ErrNoObject is the error of an import whose provider found no real object
// with the given ID.
var ErrNoObject = errors.New("no real object has this ID")

// Import adds the real object with the given ID to the state, at an address
// that the configuration has and the state has not. It changes no real
// object. If the provider reports that there is no such object, the error is
// ErrNoObject; any other failure says nothing about whether one exists. Like
// Refresh, it gets the values that a plan gets.
func (d *Dir) Import(ctx context.Context, address, id string) error {
	_, err := d.reading("import").run(ctx, "import", "-input=false", "-no-color", lockTimeout, address, id)
	if saysNoObject(err) {
		return fmt.Errorf("%w: %w", ErrNoObject, err)
	}
	return err
}

// saysNoObject reports whether the error of an import is the provider's
// answer that there is no such object. An import whose output was not read to
// its end gives no such answer, whatever the part that was read says.
func saysNoObject(err error) bool {
	var failed *Error
	var exit *exec.ExitError
	return !errors.Is(err, ErrOutputCut) &&
		errors.As(err, &failed) && errors.As(failed.Err, &exit) && exit.ExitCode() == 1 && noObject(failed.Output)
}

// noObjectSummary is how Terraform and OpenTofu, from 1.6 to the newest
// tested, head the one error of an import whose provider prepared the import
// and then, reading the object, found none. The text below it differs between
// versions and is wrapped to a width, so it is not looked at.
const noObjectSummary = "Error: Cannot import non-existent remote object"

// noObject reports whether the output of a failed import says that the object
// does not exist, and nothing else: with a second error beside it, or with
// any other error, nobody knows.
func noObject(output string) bool {
	errors, found := 0, false
	for line := range strings.Lines(output) {
		// The engines draw a bar in front of a message when they think that
		// someone is watching.
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "│"))
		if strings.HasPrefix(line, "Error: ") {
			errors++
			found = found || line == noObjectSummary
		}
	}
	return found && errors == 1
}

// StatePush replaces the state in the backend with the given file. The engine
// refuses a state that is not newer than the one there.
func (d *Dir) StatePush(ctx context.Context, file string) error {
	file, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	_, err = d.run(ctx, "state", "push", lockTimeout, file)
	return err
}

func (d *Dir) run(ctx context.Context, command string, args ...string) ([]byte, error) {
	return d.exec(ctx, stopTime, nil, command, args...)
}

// lines passes each complete line that is written to it on to f.
type lines struct {
	f    func([]byte)
	rest []byte
}

func (l *lines) Write(p []byte) (int, error) {
	l.rest = append(l.rest, p...)
	for {
		i := bytes.IndexByte(l.rest, '\n')
		if i < 0 {
			return len(p), nil
		}
		l.f(l.rest[:i])
		l.rest = l.rest[i+1:]
	}
}

func (d *Dir) exec(ctx context.Context, stop time.Duration, line func([]byte), command string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, d.binary, append([]string{command}, args...)...)
	cmd.Dir = d.Path
	// A shared data directory would mix up the workspaces that run in parallel.
	cmd.Env = slices.DeleteFunc(append(os.Environ(), d.env...), func(v string) bool {
		return strings.HasPrefix(v, "TF_DATA_DIR=")
	})
	cmd.Env = append(cmd.Env, "TF_IN_AUTOMATION=1", "TF_INPUT=0", "CHECKPOINT_DISABLE=1")
	// Here, and not once in Open: no command may run with options that nobody
	// looked at, whatever was added to the environment since.
	if err := checkArgs(cmd.Env); err != nil {
		return nil, err
	}
	if _, err := planValues(cmd.Env); err != nil {
		return nil, err
	}
	var own *group
	interrupt := func() error {
		if own != nil {
			return own.interrupt()
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	again, told := make(chan os.Signal, 10), make(chan struct{})
	// Killing the engine would leave its providers running.
	cmd.Cancel = func() error {
		defer close(told)
		if d.apply != nil {
			// Both before the engine is told: what it reports because of it
			// is read later, and no further interrupt is missed. The one that
			// led here cannot come again: it was delivered to whoever asked
			// for it at the time.
			d.apply.interrupted.Store(true)
			signal.Notify(again, os.Interrupt)
		}
		if err := interrupt(); err != nil {
			return cmd.Process.Kill() // Windows has no interrupt
		}
		return nil
	}
	// After a cancel, the engine gets this long to stop by itself.
	cmd.WaitDelay = stop

	// The output is read here and not by os/exec, to know for certain whether
	// it was read to its end. Wait reports that only for a command that
	// succeeded: for one that failed it returns the exit status and says
	// nothing of output that was left behind. And a failed apply is the one
	// that recover is run for.
	var stdout, stderr bytes.Buffer
	var reader *lines
	var out io.Writer = &stdout
	if line != nil {
		reader = &lines{f: line}
		out = io.MultiWriter(&stdout, reader)
	}
	name := filepath.Base(d.binary) + " " + command
	if d.apply != nil {
		var err error
		if own, err = ownGroup(cmd, d.unguarded); err != nil {
			return nil, newError(name, err, nil, nil)
		}
	}
	defer func() {
		if own != nil {
			own.release()
		}
	}()
	started := func(err error) error { return err }
	if d.isolated != nil {
		if d.apply != nil {
			return nil, errors.New("-isolate: only a plan is run apart, and not an apply")
		}
		phase := isolate.Run
		if command == "init" {
			phase = isolate.Init
		}
		var err error
		if started, err = d.isolated.Command(cmd, phase, d.seen); err != nil {
			return nil, err
		}
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		return nil, newError(name, err, nil, nil)
	}
	errRead, errWrite, err := os.Pipe()
	if err != nil {
		outRead.Close()
		outWrite.Close()
		return nil, newError(name, err, nil, nil)
	}
	cmd.Stdout, cmd.Stderr = outWrite, errWrite
	err = started(cmd.Start())
	outWrite.Close()
	errWrite.Close()
	if err != nil {
		outRead.Close()
		errRead.Close()
		if d.isolated != nil {
			if cmd.Process != nil {
				cmd.Wait() // it has said why, and ends
			}
			return nil, err
		}
		return nil, newError(name, err, nil, nil)
	}
	var forced atomic.Bool
	ended := make(chan struct{})
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		select {
		case <-ended:
			return
		case <-told:
		}
		for {
			// The system makes one of two signals that arrive together.
			select {
			case <-ended:
				return
			case <-time.After(100 * time.Millisecond):
			}
			select {
			case <-ended:
				return
			case <-again:
				if interrupt() == nil {
					forced.Store(true)
				}
			}
		}
	}()
	read := make(chan error, 2)
	go func() { _, err := io.Copy(out, outRead); read <- err }()
	go func() { _, err := io.Copy(&stderr, errRead); read <- err }()
	err = cmd.Wait()
	close(ended)
	<-passed
	signal.Stop(again)
	// The engine has ended. Its output ends when everything that it started
	// has let go of it as well, such as a provider that is still running. If
	// that takes too long, reading stops, and what was printed last may be
	// missing.
	cut := false
	var late <-chan time.Time
	if stop > 0 {
		timer := time.NewTimer(stop)
		defer timer.Stop()
		late = timer.C
	}
	for range 2 {
		select {
		case readErr := <-read:
			cut = cut || readErr != nil
		case <-late:
			cut, late = true, nil
			outRead.Close() // ends both readers
			errRead.Close()
			<-read
		}
	}
	outRead.Close()
	errRead.Close()
	if reader != nil && !cut && len(bytes.TrimSpace(reader.rest)) > 0 {
		line(reader.rest) // a last line without its line break
	}
	if cut && err == nil {
		err = exec.ErrWaitDelay // as os/exec calls it
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if cut {
			err = errors.Join(err, ErrOutputCut)
		}
		failed := newError(name, err, stdout.Bytes(), stderr.Bytes())
		// Exited is false for a process that a signal ended.
		failed.Signaled = cmd.ProcessState != nil && !cmd.ProcessState.Exited()
		failed.Forced = forced.Load()
		if own != nil && Stopped(failed) != "" {
			// The engine did not stop its providers, and one of them can still
			// be creating. Whoever reads the state now, and recovers, must not
			// do so beside it.
			own.end()
			own = nil
		}
		return nil, failed
	}
	return stdout.Bytes(), nil
}

// unguarded warns that nothing ends the engine any more if this process dies.
func (d *Dir) unguarded() {
	if d.warn != nil {
		d.warn("the process that ends the engine if tfbraid is killed has died: if tfbraid is killed now, look for an engine that is still running before you recover")
	}
}

// ErrOutputCut is in the error of a command whose output was not read to its
// end. Whoever follows the engine line by line, as an apply follows what was
// started, then does not know that it saw everything.
var ErrOutputCut = errors.New("the output of the engine was not read to its end")

// allowedArgs are the options that the environment may add to the commands of
// the engine (DESIGN.md 13.6). None of them changes what a plan covers, what
// an apply changes, or which state a command reads and writes, for any
// command that this package runs. New options are refused until checked.
//
// -lock is not among them. The engines pass -lock=false on to "state push"
// and to the apply of a saved plan, which tfbraid runs on the shared state,
// and both then write it while someone else holds its lock. -lock-timeout is
// harmless: where it matters, tfbraid gives its own, later, and the later one
// counts.
var allowedArgs = []string{
	"compact-warnings", "input", "lock-timeout", "no-color", "parallelism", "var", "var-file",
}

// knownArgs are options of the engines that are not allowed, by which an error
// may call them. Any other word can be a part of a secret, as in
// -var 'password=a -b', and an error does not repeat it.
var knownArgs = []string{
	"allow-deferral", "auto-approve", "backend", "backend-config", "backup", "chdir", "config", "consolidate-errors", "consolidate-warnings",
	"destroy", "detailed-exitcode", "exclude", "exclude-file", "force", "force-copy", "from-module", "generate-config-out", "get",
	"ignore-remote-version", "json", "json-into", "lock", "lockfile", "migrate-state", "out", "plugin-dir", "reconfigure", "refresh",
	"refresh-only", "replace", "show-sensitive", "state", "state-out", "target", "target-file", "test-directory", "upgrade",
}

// checkArgs refuses an environment in which TF_CLI_ARGS, or a variable whose
// name starts with TF_CLI_ARGS_, holds an option that is not in allowedArgs.
// The engines add the first to every command and TF_CLI_ARGS_<command> to
// that command, in front of the options that tfbraid gives; the command
// "state push" reads TF_CLI_ARGS_state_push. All of them are checked, whatever
// command they name: -force for a state push switches off the check of serial
// and lineage that a commit relies on, -backend-config for an init moves the
// state of a private workspace away from its snapshot, and so on.
//
// The variables are not taken out of the environment instead. Someone who set
// one expects it to count, and must be told that it does not.
func checkArgs(env []string) error {
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		// Windows finds a variable whatever the case of its name.
		if upper := strings.ToUpper(name); upper != "TF_CLI_ARGS" && !strings.HasPrefix(upper, "TF_CLI_ARGS_") {
			continue
		}
		for _, word := range strings.Fields(value) {
			option, isOption := optionOf(word)
			switch {
			case !isOption || slices.Contains(allowedArgs, option):
			case slices.Contains(knownArgs, option):
				return fmt.Errorf("%s contains -%s, which tfbraid does not allow: the environment may only add -%s to the commands of the engine",
					name, option, strings.Join(allowedArgs, ", -"))
			default:
				return fmt.Errorf("%s contains a word with a dash in front that is none of the options that tfbraid allows. It is not shown, because it can be a part of a value: "+
					"the environment may only add -%s to the commands of the engine, and a value with white space and a dash after it belongs in a file or in TF_VAR_<name>",
					name, strings.Join(allowedArgs, ", -"))
			}
		}
	}
	return nil
}

// optionOf returns the name of the option that a word of TF_CLI_ARGS gives,
// if the engine can take the word for an option. The engines split the value
// as a shell does: quotes and backslashes in front of the dash vanish, so
// they do not hide an option here either, and a name with one of them in it
// is none of allowedArgs. A word that is no option is the value of the option
// before it; if it is not, the engine refuses it, or ignores it for a command
// that only reads.
func optionOf(word string) (name string, isOption bool) {
	word, isOption = strings.CutPrefix(strings.TrimLeft(word, `"'\`), "-")
	name, _, _ = strings.Cut(strings.TrimPrefix(word, "-"), "=")
	return strings.TrimRight(name, `"'`), isOption
}
