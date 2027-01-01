package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/azblob"
	gcscoord "github.com/yusukensanta/tfbraid/internal/coord/gcs"
	"github.com/yusukensanta/tfbraid/internal/coord/postgres"
	s3coord "github.com/yusukensanta/tfbraid/internal/coord/s3"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/trace"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

// command holds what all commands share: options, and how a report is shown.
type command struct {
	name           string
	flags          *flag.FlagSet
	stdout, stderr io.Writer
	where          *string
	whereBy        string // the setting that it comes from
	asJSON         *bool
	markdown       *string
	// commit is the base commit, or nil, and workspace the one that is selected.
	commit    *config.Commit
	workspace string
	// dir is the directory of the root module, as configure was given it.
	dir string
	// settings is the commit that configure read the settings from, as git
	// is asked for it: whatever else of the repository says how the command
	// works, as its policy, is read from the same one.
	settings string
	// underived says why no coordinator follows from the backend.
	underived error
	// mayNotWrite says that there is no directory for a SQLite log and that
	// none can be made, so that a plan does not try to make a log.
	mayNotWrite bool
	// inputPaths is the option -input of a command that has it, and
	// inputsByDefault where the command wants to know that nobody gave it.
	inputPaths      *[]string
	inputsByDefault *bool
	// keepState is the option -keep-state of a command that has it.
	keepState *string
	// strict is "mode: strict" of the base branch: configure sets it.
	strict bool
	// observe, observeWrites, and enforce are "proxy" of the base branch:
	// configure sets them.
	observe, observeWrites, enforce bool
	// switches says that a mode command writes, and does not only show.
	switches bool
	// leaveLFS takes lfs.leave of the file. Recover has none: it reads the
	// setting itself, and not from HEAD (tx.Recover).
	leaveLFS *[]string
}

func newCommand(name, usage string, stdout, stderr io.Writer) *command {
	c := bareCommand(name, usage, stdout, stderr)
	c.asJSON = c.flags.Bool("json", false, "print the report as JSON (docs/spec/report.schema.json)")
	c.markdown = c.flags.String("markdown", "", "also write the report as a pull request comment to `file`")
	return c
}

// bareCommand is a command without the options for a report.
func bareCommand(name, usage string, stdout, stderr io.Writer) *command {
	c := &command{name: name, flags: flag.NewFlagSet("tfbraid "+name, flag.ContinueOnError), stdout: stdout, stderr: stderr}
	c.flags.SetOutput(stderr)
	c.flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n  tfbraid %s\n\nOptions:\n", usage)
		c.flags.PrintDefaults()
	}
	c.where = c.flags.String("coordinator", "",
		"where transactions are registered: s3://bucket/prefix, gcs://bucket/prefix, azblob://account/container/prefix, postgres://host:port/database/schema, or sqlite:`path` (default: $TFBRAID_COORDINATOR, else "+config.Path+" of the base branch, else beside the state)")
	return c
}

// change adds the options that say which change is meant.
func (c *command) change(opt *tx.PlanOptions) {
	base := ""
	if ref := os.Getenv("GITHUB_BASE_REF"); ref != "" {
		base = "refs/remotes/origin/" + ref // the whole name, which no other ref has
	}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.flags.StringVar(&opt.Base, "base", base, "`commit` of the base branch, as this clone has it: fetch first (default in GitHub Actions: the base of the pull request)")
	c.flags.StringVar(&opt.Head, "head", "HEAD", "`commit` of the change. For an apply with -digest: the commit that the approved plan was made of, "+
		"with all 40 or 64 digits of its ID, as the report of the plan has it (head_sha)")
	c.engine(&opt.Engine)
	c.flags.StringVar(&opt.PRRef, "pr", "", "pull request of the change, such as owner/repo#12")
	c.inputs(&opt.Inputs, &opt.DefaultInputs)
	c.flags.Func("accept-loss", "for a resource `address` that was not found and whose object may be where the provider looked before (STATE_DRIFT): "+
		"plan and apply it all the same. An object that is still there stays, in no state. May be given more than once, and an apply needs it beside the digest", func(address string) error {
		opt.AcceptLoss = append(opt.AcceptLoss, address)
		return nil
	})
	c.leaveLFS = &opt.LeaveLFS
	opt.Log = c.stderr
}

// inputs adds the option that names what the plan needs and git does not
// track. configure puts the paths of .tfbraid/config.yaml before those of the
// option, and tells byDefault, if not nil, that the option was not given: a
// transaction that is continued or recovered then goes by what it recorded.
func (c *command) inputs(paths *[]string, byDefault *bool) {
	c.inputPaths, c.inputsByDefault = paths, byDefault
	c.flags.Func("input", "also plan with this file or directory of the root module that git does not track, such as terraform.tfvars; "+
		"a `path` relative to -dir, may be given more than once, and adds to \"inputs\" in "+config.Path+" of the base branch", func(path string) error {
		*paths = append(*paths, path)
		return nil
	})
}

// keep adds the option that names where the state may be kept if the backend
// refuses it. configure puts the directory of .tfbraid/config.yaml in its
// place when the option is not given.
func (c *command) keep(dir *string) {
	c.keepState = dir
	c.flags.StringVar(dir, "keep-state", "", "if the changes are applied and the backend does not take the state, keep the state of the transaction in this `directory`, "+
		"for \"recover -state\". The file has every attribute, secrets included, and is not encrypted: name a place that is protected "+
		"(default: \"keep_state\" in "+config.Path+" of the base branch, else nothing is kept)")
}

// isolate adds the options of running the engine apart from the job. The
// function that it returns gives the settings, or nil without the option, and
// an error if this machine cannot do it.
func (c *command) isolate() func() (*isolate.Settings, error) {
	var set isolate.Settings
	on := c.flags.Bool("isolate", false, "run the engine, and the code of the change that it starts, apart from the job: without its processes, files, and variables. "+
		"Linux only; an error where it cannot be done. For a plan only: an apply that misses a file would stop half way. It does not protect what the engine itself is given, which are the state and the credentials of the cloud, "+
		"nor the network, and it does not make a plan true: code of the change can still falsify what this command reports about it")
	// The prefixes are read from the list that decides, so that the help
	// leaves none out.
	families := isolate.Families()
	c.flags.Func("isolate-env", "with -isolate: also give the engine the variable of this `name`, may be given more than once. "+
		"It has PATH, HOME, those of language, proxies, and certificates, and "+strings.Join(families[:len(families)-1], ", ")+", and "+families[len(families)-1]+
		"; the log names the others", func(name string) error {
		if name == "" || strings.ContainsAny(name, "=*") {
			return errors.New("not the name of a variable")
		}
		set.Env = append(set.Env, name)
		return nil
	})
	c.flags.Func("isolate-file", "with -isolate: let the engine read this file or directory outside of the root module, by its absolute `path`, "+
		"such as a file of credentials; may be given more than once", func(path string) error {
		set.Files = append(set.Files, path)
		return nil
	})
	keys := c.flags.Bool("isolate-credentials", false, "with -isolate: give the engine credentials of AWS of its own, those of TFBRAID_ISOLATED_AWS_ACCESS_KEY_ID, TFBRAID_ISOLATED_AWS_SECRET_ACCESS_KEY, "+
		"and TFBRAID_ISOLATED_AWS_SESSION_TOKEN, and none of the job, with which tfbraid reads the state and the coordinator. "+
		"With a coordinator in S3, an error unless they are refused there; with one in Google Cloud Storage or Azure Blob Storage, an error always; with one in Postgres or in a file, the coordinator is not tried, and the log says so. An error as well if they can read the state in S3. It does not protect the state of this root module, which the engine is given, nor does it help against someone who can change the workflow")
	return func() (*isolate.Settings, error) {
		given := isolate.KeysGiven(os.LookupEnv)
		switch {
		case *keys && !*on:
			return nil, errors.New("-isolate-credentials is only for -isolate: without it, the code of the change can read the credentials of tfbraid from its process")
		case !*keys && len(given) > 0:
			return nil, fmt.Errorf("%s: set, but only -isolate-credentials gives the engine these credentials. Without that option it would have those of tfbraid", strings.Join(given, ", "))
		case *keys:
			var err error
			if set.Keys, err = isolate.KeysFrom(os.LookupEnv); err != nil {
				return nil, err
			}
		}
		if !*on {
			if len(set.Env)+len(set.Files) > 0 {
				return nil, errors.New("-isolate-env and -isolate-file are only for -isolate")
			}
			return nil, nil
		}
		return &set, set.Ready()
	}
}

func (c *command) engine(binary *string) {
	c.flags.StringVar(binary, "engine", "", "terraform or tofu `binary` (default: $TFBRAID_ENGINE, else "+config.Path+" of the base branch, else whichever is installed)")
}

// actor adds the option -actor of a command whose transaction or journal
// records who ran it. Its default is what the environment names
// (defaultActor); the name is only for the record.
func (c *command) actor(usage string) *string {
	return c.flags.String("actor", defaultActor(os.Getenv), usage)
}

// botLogin is how the login of an app ends on GitHub, and of no person: a
// login has letters, digits and hyphens.
const botLogin = "[bot]"

// defaultActor is who a command records where -actor is not given: who
// started the workflow (GITHUB_ACTOR), and else who is logged in (USER). The
// login of a bot, which ends in "[bot]", is an agent, and every other name a
// person: so a merge by an app is not on record as that of a person. It is
// the one place of the binary that makes this default. The action passes
// -actor always, by the same rule in its script, for a job whose tfbraid is
// older than this default: TestTheActionNamesTheActorAlike holds the two
// against each other.
//
// On a runner of GitHub Actions, who is logged in is the runner and nobody
// who asked: without a login there, the name is "unknown". Containers often
// have neither variable.
func defaultActor(getenv func(string) string) string {
	login := getenv("GITHUB_ACTOR")
	switch {
	case strings.HasSuffix(login, botLogin):
		return "agent:" + login
	case login != "":
		return "human:" + login
	case getenv("GITHUB_ACTIONS") == "true":
		return "human:unknown"
	}
	return "human:" + cmp.Or(getenv("USER"), "unknown")
}

// parseActor reads what -actor said: kind:name, with one of the kinds that a
// record can have (coord.ActorKinds). Every command asks here, before it reads
// a setting or opens the coordinator: the registry refuses another kind as
// well, but only at the reservation, when the plan has run.
func parseActor(value string) (registry.Actor, error) {
	kind, who, _ := strings.Cut(value, ":")
	if who == "" || !slices.Contains(coord.ActorKinds, kind) {
		return registry.Actor{}, fmt.Errorf("-actor %q: want kind:name with kind human, agent, or system, such as agent:claude", value)
	}
	return registry.Actor{Kind: kind, Name: who}, nil
}

// switcher reads what -actor of "mode aggressive" said: human:name, and
// nothing else. An option that was not given, where there is no default, is
// told what to give.
func switcher(value string) (registry.Actor, error) {
	if value == "" {
		return registry.Actor{}, fmt.Errorf("-actor is required, as -actor human:name: %w", registry.ErrNotAPerson)
	}
	actor, err := parseActor(value)
	if err == nil {
		err = registry.MaySwitchBack(actor)
	}
	if err != nil {
		return registry.Actor{}, fmt.Errorf("-actor %q: %w", value, registry.ErrNotAPerson)
	}
	return actor, nil
}

// configure settles what the options leave open: the environment, then
// .tfbraid/config.yaml, then the defaults (DESIGN.md 13.11). The file is read
// from the commit rev of the repository that dir is in, never from the work
// tree: a pull request must not choose its own checks (13.10). engine and
// untested are the options -engine and -allow-untested-engine of a command
// that has them.
//
// A command has one commit for its settings: the one that the file is read
// from is the one that the backend is read from for a coordinator that
// nothing names, and the one that the settings of AWS are compared with
// (baseOfSettings). It is the base of the command but for one case. In a job
// for a pull request, a base that is HEAD, by default or as "-base HEAD",
// gives the settings of the base of the pull request, and stays HEAD for
// everything else: what a plan or an apply with "-base HEAD" plans against,
// and what reconcile and rollback without -base compare and apply. There the
// two are different commits. The policy of a plan belongs to the plan, and
// is read from the commit that is planned against (tx.policyAt).
func (c *command) configure(ctx context.Context, dir, rev string, engine *string, untested *bool) error {
	rev, err := baseOfSettings(ctx, dir, rev)
	if err != nil {
		return err
	}
	c.settings, c.dir = rev, dir
	// The files that the environment names for tracing: before anything of a
	// change runs, which could write others, and after the check of the
	// settings of git that a plan with -isolate makes before it runs git.
	trace.From(ctx).Load(ctx, dir)
	file, commit, err := config.Load(ctx, dir, rev)
	switch {
	case errors.Is(err, config.ErrNoRepository):
		// Nothing to read. A command that needs the repository says so itself.
	case (c.name == "status" || c.name == "export" || c.name == "show" || c.name == "mode") && errors.Is(err, exec.ErrNotFound):
		// These need git for nothing else.
	case err != nil:
		return err
	}
	// Before the coordinator is opened and before an engine runs: both read
	// the settings of AWS.
	if err == nil {
		if err := tx.CheckSettingsOfAWS(ctx, dir, rev); err != nil {
			return err
		}
	}
	opt := config.Options{Coordinator: *c.where}
	if engine != nil {
		opt.Engine = *engine
	}
	if c.inputPaths != nil {
		opt.Inputs = *c.inputPaths
	}
	if c.keepState != nil {
		opt.KeepState = *c.keepState
	}
	// Given, even with the value of the default, an option wins over the file.
	c.flags.Visit(func(f *flag.Flag) {
		if f.Name == "allow-untested-engine" {
			opt.AllowUntestedEngine = untested
		}
	})
	set := config.Resolve(file, opt, dir, os.Getenv)
	derived := set.Coordinator == ""
	if derived {
		// Before the workspace is read from the directory of the engine, and
		// before a log beside a local state is looked for there: neither is
		// taken from a commit.
		if err := config.CheckDataDir(ctx, dir); err != nil {
			return err
		}
	}
	workspace, err := config.Workspace(dir, os.Getenv)
	c.commit, c.workspace = commit, workspace // empty if it cannot be read, which has no state
	if derived {
		// A workspace has a state of its own, so its transactions have nothing
		// to do with those of another one. A coordinator that was given is
		// used as it is, whatever is selected.
		if err == nil {
			set.Coordinator, err = commit.Coordinator(ctx, workspace)
		}
		if err != nil {
			c.underived = err
		}
	}
	if err := config.CheckRunner(set.Coordinator, os.Getenv); err != nil {
		// A command that only reads reserves nothing, so it only misleads.
		if !c.onlyReads() {
			return err
		}
		c.logf("warning: %v", err)
	}
	if path, local := strings.CutPrefix(set.Coordinator, "sqlite:"); derived && local && (!c.onlyReads() || c.makesKey()) {
		// The file is in .terraform, which an engine only makes when it has
		// something of its own to put there. A command that makes no file
		// makes no directory for one.
		err := os.MkdirAll(filepath.Dir(path), 0o755)
		if c.makesKey() && sqlite.MayNotWrite(err) {
			c.mayNotWrite = true // a plan goes on without a key (13.6)
		} else if err != nil {
			return err
		}
	}
	*c.where, c.whereBy = set.Coordinator, config.CoordinatorBy(opt, os.Getenv)
	c.strict, c.observe, c.observeWrites, c.enforce = set.Strict, set.Observe, set.ObserveWrites, set.Enforce
	if engine != nil {
		*engine = defaultEngine(set.Engine)
		c.sayWrapped(*engine)
	}
	if untested != nil {
		*untested = set.AllowUntestedEngine
	}
	if c.inputPaths != nil {
		*c.inputPaths = set.Inputs
	}
	if c.inputsByDefault != nil {
		*c.inputsByDefault = len(opt.Inputs) == 0
	}
	if c.keepState != nil {
		*c.keepState = set.KeepState
	}
	if c.leaveLFS != nil {
		*c.leaveLFS = set.LeaveLFS
	}
	return nil
}

// refused is how plan, apply, rollback, and reconcile end where configure or
// coordinator refuses: with a report that has a finding and next actions, if
// the error is of settings or credentials that a change can alter or of a base
// whose name is not clear
// (tx.Refused, DESIGN.md 13.11), and else with the error. The log has the
// error as it is in both cases: it names the file, or what the name can be.
// The other commands end with the error, as they have no base of a change.
func (c *command) refused(err error) (report.Report, error) {
	rep, refused := tx.Refused(c.name, time.Now(), err, c.stderr)
	if !refused {
		return report.Report{}, err
	}
	c.logf("%v", err)
	return rep, nil
}

// baseOfSettings returns the commit that a command reads its settings from,
// given the base that it has: rev, but for HEAD in a run for a pull request
// (GITHUB_BASE_REF). What is checked out there is the change, and HEAD is no
// base of it: the base is that of the pull request, as origin has it. So a
// change chooses neither the coordinator nor the mode of a command that was
// given no base (status, show, export, mode, and land, recover, rollback and
// reconcile without -base), as it chooses none of plan and apply (13.10).
// Another base than HEAD is what the command was told, and stays: only the
// literal name is replaced. "@", "HEAD~0", and the ID of the commit that is
// checked out name the same commit and are read as that commit.
//
// A clone that lacks the branch gets an error, and no command reads the
// settings of the change in its place: the job fetches the base branch.
func baseOfSettings(ctx context.Context, dir, rev string) (string, error) {
	ref := os.Getenv("GITHUB_BASE_REF")
	if rev != "HEAD" || ref == "" {
		return rev, nil
	}
	if _, err := config.Locate(ctx, dir); err != nil {
		return rev, nil // no repository, or no git: the caller says what follows from it
	}
	if _, err := config.ResolveCommit(ctx, dir, "HEAD"); err != nil {
		return rev, nil // no commit, and so no change
	}
	base := "refs/remotes/origin/" + ref
	if _, err := config.ResolveCommit(ctx, dir, base); err != nil {
		return "", errtext.Errorf("in a job for a pull request (GITHUB_BASE_REF), %s and the settings of AWS are read from the base of the pull request, "+
			"and not from what is checked out, which is the change. Fetch the base branch into the clone before this command: %w", config.Path, err)
	}
	return base, nil
}

// onlyReads reports whether the command, with the options that it was given,
// does nothing but read the coordinator: plan, status, export, show, mode
// without a mode to switch to, reconcile -dry-run, and recover -show (DESIGN.md 13.6, "Commands that only read").
// It is the one answer for everything that depends on it: how the coordinator
// is opened, and whether a SQLite log on a hosted runner is refused. Ask
// after the options are parsed.
func (c *command) onlyReads() bool {
	given := func(option string) bool {
		f := c.flags.Lookup(option)
		return f != nil && f.Value.String() == "true"
	}
	switch c.name {
	case "plan", "status", "export", "show":
		return true
	case "mode":
		return !c.switches
	case "reconcile":
		return given("dry-run")
	case "recover":
		return given("show")
	}
	return false
}

// makesKey reports whether the command, which only reads, may still create
// the key for digests: only a plan, whose digest is what gets approved.
func (c *command) makesKey() bool { return c.name == "plan" && !c.mayNotWrite }

func defaultEngine(binary string) string {
	if binary != "" {
		return binary
	}
	if _, err := exec.LookPath("terraform"); err != nil {
		return "tofu"
	}
	return "terraform"
}

// sayWrapped tells the user when the file that runs for an engine named
// without a directory is not the file of that name: engine.Find goes around
// the wrapper script that the setup actions of GitHub install by default.
// logf writes a line of the command to standard error. What an engine
// printed, inside an error, follows on lines that are marked as passed on,
// and no name can break the line (package logline).
func (c *command) logf(format string, args ...any) {
	logline.Printf(c.stderr, "tfbraid "+c.name+": ", format, args...)
}

func (c *command) sayWrapped(name string) {
	found, err := engine.Find(name)
	if err != nil || filepath.Base(name) != name || !strings.HasPrefix(filepath.Base(found), name+"-bin") {
		return // not found: the command that needs the engine says so
	}
	c.logf("engine %s, the binary behind the wrapper script %s", found, name)
}

// run parses the arguments and shows the report of do. args are the arguments
// that are not options; a command that takes none gets an error for any.
func (c *command) run(ctx context.Context, args []string, maxArgs int, do func(rest []string) (report.Report, error)) int {
	// Options may come after the other arguments, too: "recover <tx> -json".
	// The flag package stops at the first argument that is not an option.
	var rest []string
	for {
		if err := c.flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return exitOK
			}
			return exitError
		}
		if c.flags.NArg() == 0 {
			break
		}
		rest, args = append(rest, c.flags.Arg(0)), c.flags.Args()[1:]
	}
	var rep report.Report
	var err error
	if len(rest) > maxArgs {
		err = fmt.Errorf("unexpected argument %q", rest[maxArgs])
	} else {
		rep, err = do(rest)
	}
	if err != nil {
		// Standard error gets the error as it is, with what an engine
		// printed. The report, which becomes a comment on a pull request and
		// goes wherever its JSON is sent, gets it without (DESIGN.md 13.10).
		c.logf("%v", err)
		public := errors.New(errtext.Public(err))
		if rep.Result == "" || rep.Result == report.OK {
			failed := report.Failed(c.name, time.Now(), public)
			failed.Transaction, failed.Writes, failed.Findings = rep.Transaction, rep.Writes, rep.Findings
			rep = failed
		} else {
			rep.Error = public.Error()
		}
	}
	// The JSON is made before anything is shown: a report that cannot be
	// written as JSON is answered as any internal error is, with an error
	// report and exit code 1, and the comment then says the same. Nothing on
	// standard output and the exit code of the result would tell whoever
	// reads the report that there was none.
	var doc []byte
	if *c.asJSON {
		var encErr error
		if doc, encErr = encode(rep); encErr != nil {
			c.logf("the report cannot be written as JSON: %v", encErr)
			failed := report.Failed(c.name, time.Now(), errors.New("the report could not be written as JSON; the log of the command says why"))
			failed.Transaction = rep.Transaction
			rep = failed
			if doc, encErr = encode(rep); encErr != nil {
				c.logf("%v", encErr)
				return exitError
			}
		}
	}
	// The result that the command ends with. It is sent when every store is
	// closed and the report is written (run). Nothing of it is in the report.
	trace.From(ctx).Report(rep)
	if *c.markdown != "" {
		if err := os.WriteFile(*c.markdown, []byte(rep.Markdown()), 0o644); err != nil {
			c.logf("%v", err)
			return exitError
		}
	}
	if *c.asJSON {
		if _, err := c.stdout.Write(doc); err != nil {
			c.logf("write the report: %v", err)
			return exitError
		}
	} else if err == nil {
		fmt.Fprint(c.stdout, strings.TrimPrefix(rep.Markdown(), report.Marker+"\n"))
	}
	return rep.ExitCode()
}

// encode returns the report as the JSON that a command prints.
func encode(rep report.Report) ([]byte, error) {
	var doc bytes.Buffer
	out := json.NewEncoder(&doc)
	out.SetIndent("", "  ")
	err := out.Encode(rep)
	return doc.Bytes(), err
}

// coordinator opens the coordinator: for writing, which creates it if there
// is none and brings a SQLite log to the newest schema, or, for a command
// that only reads, without a write, but for the key for digests that a plan
// may create (DESIGN.md 13.6, "Commands that only read"). Without required,
// the result is nil where no coordinator follows from anything.
func (c *command) coordinator(ctx context.Context, required bool) (coord.Coordinator, error) {
	where := *c.where
	scheme, rest, _ := strings.Cut(where, ":")
	switch {
	case where == "" && required:
		return nil, fmt.Errorf("-coordinator is required: %s, here or as \"coordinator\" in %s of the base branch. None follows from the backend: %w", config.Coordinators, config.Path, c.underived)
	case where == "":
		c.logf("no coordinator, so no conflicts are forecast. None follows from the backend: %v", c.underived)
		return nil, nil
	}
	if err := config.CheckCoordinator(where); err != nil {
		return nil, fmt.Errorf("the value of %s is no address of a coordinator: %w", c.whereBy, err)
	}
	switch {
	case scheme == "sqlite" && rest != "":
		switch {
		case !c.onlyReads():
			return sqlite.Open(ctx, rest)
		case c.makesKey():
			store, made, err := sqlite.OpenForPlan(ctx, rest)
			return c.withoutLog(store, made, err)
		}
		store, err := sqlite.OpenReadOnly(ctx, rest)
		return c.withoutLog(store, false, err)
	case scheme == "s3" && strings.HasPrefix(rest, "//"):
		bucket, prefix, _ := strings.Cut(strings.TrimPrefix(rest, "//"), "/")
		client, err := s3Client(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case !c.onlyReads():
			return s3coord.Open(ctx, client, bucket, prefix, s3coord.Log(c.logf))
		case c.makesKey():
			store, err := s3coord.OpenForPlan(ctx, client, bucket, prefix, s3coord.Log(c.logf))
			return c.withoutLog(store, false, err)
		}
		store, err := s3coord.OpenReadOnly(ctx, client, bucket, prefix, s3coord.Log(c.logf))
		return c.withoutLog(store, false, err)
	case scheme == "gcs" && strings.HasPrefix(rest, "//"):
		bucket, prefix, _ := strings.Cut(strings.TrimPrefix(rest, "//"), "/")
		if err := config.NotInRepository(ctx, gcscoord.CredentialsFile()); err != nil {
			return nil, tx.CredentialsOfRepository(ctx, c.dir, fmt.Errorf("the credentials for Google Cloud, by %s or of gcloud: %w", gcscoord.CredentialsVariable, err))
		}
		client, err := gcscoord.FromEnvironment(ctx, c.logf)
		if err != nil {
			return nil, err
		}
		switch {
		case !c.onlyReads():
			return gcscoord.Open(ctx, client, bucket, prefix, gcscoord.Log(c.logf))
		case c.makesKey():
			store, err := gcscoord.OpenForPlan(ctx, client, bucket, prefix, gcscoord.Log(c.logf))
			return c.withoutLog(store, false, err)
		}
		store, err := gcscoord.OpenReadOnly(ctx, client, bucket, prefix, gcscoord.Log(c.logf))
		return c.withoutLog(store, false, err)
	case scheme == "azblob" && strings.HasPrefix(rest, "//"):
		client, err := azureClient(ctx, strings.TrimPrefix(rest, "//"), c.logf)
		if err != nil {
			return nil, tx.CredentialsOfRepository(ctx, c.dir, err)
		}
		switch {
		case !c.onlyReads():
			return azblob.Open(ctx, client, azblob.Log(c.logf))
		case c.makesKey():
			store, err := azblob.OpenForPlan(ctx, client, azblob.Log(c.logf))
			return c.withoutLog(store, false, err)
		}
		store, err := azblob.OpenReadOnly(ctx, client, azblob.Log(c.logf))
		return c.withoutLog(store, false, err)
	case scheme == "postgres" && strings.HasPrefix(rest, "//"):
		at, err := postgresAddress(ctx, strings.TrimPrefix(rest, "//"))
		if err != nil {
			return nil, tx.CredentialsOfRepository(ctx, c.dir, err)
		}
		switch {
		case !c.onlyReads():
			return postgres.Open(ctx, at)
		case c.makesKey():
			store, made, err := postgres.OpenForPlan(ctx, at)
			return c.withoutLog(store, made, err)
		}
		store, err := postgres.OpenReadOnly(ctx, at)
		return c.withoutLog(store, false, err)
	}
	return nil, fmt.Errorf("the value of %s is no address of a coordinator: want %s", c.whereBy, config.Coordinators)
}

// postgresAddress reads the address behind postgres://. The files by which
// the role and its password are found must not be of the repository: a change
// could have made them.
func postgresAddress(ctx context.Context, where string) (postgres.Address, error) {
	at, err := postgres.Parse(where)
	if err != nil {
		return postgres.Address{}, err
	}
	files, err := postgres.Files()
	if err != nil {
		return postgres.Address{}, err
	}
	for _, file := range files {
		if err := config.NotInRepository(ctx, file); err != nil {
			return postgres.Address{}, fmt.Errorf("the files for Postgres that the environment names (PGPASSFILE, PGSERVICEFILE, PGSSLROOTCERT, PGSSLCERT, PGSSLKEY) or that are at their usual places: %w", err)
		}
	}
	return at, nil
}

// azureApart refuses what -isolate cannot do with a coordinator in Azure.
func (c *command) azureApart(set *isolate.Settings) error {
	switch {
	case set == nil || !strings.HasPrefix(*c.where, "azblob:"):
	case set.Keys != nil:
		// As for Google Cloud Storage.
		return errors.New("-isolate-credentials is for AWS alone, and the coordinator is in Azure Blob Storage: " +
			"the engine would have the credentials of Azure that the job has, and the code of the change could read the coordinator with them")
	case azblob.UsesCLI():
		return errors.New("-isolate and the login of az do not go together: az would run outside of the isolation, with settings of the home directory. " +
			"Unset AZURE_TOKEN_CREDENTIALS and give the job credentials of its own")
	}
	return nil
}

// azureClient is a client for the address behind azblob://. What decides who
// the job is, and az where the login of az is asked for, must not be of the
// repository: a change could have made it.
func azureClient(ctx context.Context, where string, logf func(string, ...any)) (*azblob.Client, error) {
	at, err := azblob.Parse(where)
	if err != nil {
		return nil, err
	}
	file, dir, err := azblob.Sources()
	if err != nil {
		return nil, err
	}
	if err := cmp.Or(config.NotInRepository(ctx, file), config.NothingInRepository(ctx, dir)); err != nil {
		return nil, fmt.Errorf("the credentials for Azure: %w", err)
	}
	return azblob.FromEnvironment(at, logf)
}

// s3Client is a client with the settings of AWS of the environment, and with
// what options change.
func s3Client(ctx context.Context, options ...func(*awsconfig.LoadOptions) error) (*s3.Client, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, options...)
	if err != nil {
		return nil, errtext.Hide("the configuration of AWS in the environment cannot be loaded, such as the profile that AWS_PROFILE names", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		// Local and S3-compatible servers rarely serve a host per bucket.
		o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL") != "" || os.Getenv("AWS_ENDPOINT_URL_S3") != ""
	}), nil
}

// refusedToEngine finds out by trying that the credentials of the engine do not
// read what they are there to keep from it: the coordinator, and the object
// of the state (DESIGN.md 13.10, "Other credentials for the engine"). It goes
// on only where the store refused, only reads, and says in the log what was
// not tried.
func (c *command) refusedToEngine(ctx context.Context, keys *isolate.Keys) error {
	own := awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(keys.ID, keys.Secret, keys.Token))
	var tried, not []string
	if place, ok := strings.CutPrefix(*c.where, "s3://"); ok {
		client, err := s3Client(ctx, own)
		if err != nil {
			return err
		}
		bucket, prefix, _ := strings.Cut(place, "/")
		for _, key := range s3coord.Guarded(prefix) {
			if err := s3coord.Refused(ctx, client, bucket, key); err != nil {
				return fmt.Errorf("-isolate-credentials: the coordinator: %w", err)
			}
		}
		tried = append(tried, "the coordinator")
	} else {
		not = append(not, "the coordinator (there is none in S3)")
	}
	state, err := c.commit.State(ctx, c.workspace)
	if err == nil && os.Getenv("AWS_S3_ENDPOINT") != "" && os.Getenv("AWS_ENDPOINT_URL_S3") == "" {
		err = errors.New("AWS_S3_ENDPOINT names the server for the engine, and not for tfbraid")
	}
	if err == nil {
		options := []func(*awsconfig.LoadOptions) error{own}
		if state.Region != "" {
			options = append(options, awsconfig.WithRegion(state.Region))
		}
		client, err := s3Client(ctx, options...)
		if err != nil {
			return err
		}
		if err := s3coord.Refused(ctx, client, state.Bucket, state.Key); err != nil {
			return fmt.Errorf("-isolate-credentials: the state: %w", err)
		}
		tried = append(tried, "the state")
	} else {
		not = append(not, fmt.Sprintf("the state (%v)", err))
	}
	line := "nothing was tried with the credentials of the engine"
	if len(tried) > 0 {
		line = "the credentials of the engine were refused when they tried to read " + strings.Join(tried, " and ")
	}
	if len(not) > 0 {
		line += ". Not tried: " + strings.Join(not, "; ")
	}
	c.logf("-isolate-credentials: %s. Whether they may write was not tried", line)
	return nil
}

// withoutLog settles what a command that only reads does at a place where
// nothing was ever recorded, the same for every store. One whose answer is
// what the log holds ends with an error that names the place: an empty answer
// would say "nothing happened" for a place that was mistyped as much as for a
// new one. A plan and a dry run of reconcile have an answer without a log,
// and may come before anything was applied: they go on, and say so in one
// line. store is what the opening returned with the error; it reads as empty
// until something is recorded. made says that this plan made the log, to hold
// the key for its digest.
func (c *command) withoutLog(store coord.Coordinator, made bool, err error) (coord.Coordinator, error) {
	note := ""
	if made {
		note = fmt.Sprintf("there was no log at %s, and this plan made one, to hold the key for its digest. ", *c.where)
	}
	const check = "Check that it is the place that was meant"
	switch {
	case !errors.Is(err, coord.ErrNoLog):
		if made && err == nil {
			// Another process has recorded something there since.
			c.logf("%s%s", note, check)
		}
		return store, err
	case c.name == "plan":
		c.logf("warning: %snothing was ever recorded at the coordinator %s, so there was nothing that the change could conflict with. %s", note, *c.where, check)
		return store, nil
	case c.name == "reconcile":
		c.logf("warning: nothing was ever recorded at the coordinator %s, so there was no transaction that a difference could be put down to. %s", *c.where, check)
		return store, nil
	}
	store.Close() // it was only read
	return nil, errtext.Errorf("nothing was ever recorded at the coordinator %s, so there is nothing to read. %s. The first apply records there", errtext.Plain(*c.where), check)
}

func checkChange(opt *tx.PlanOptions) error {
	if opt.Base == "" {
		return errors.New("-base is required: the commit of the base branch, such as origin/main")
	}
	return nil
}

// forTheAction runs a check that action/run.sh asks for, which runs git itself
// before it starts a command, and has to know some things first:
//
//   - check-directory: the directory is a root module of the repository that the
//     checkout is of, and git takes it for nothing else.
//   - check-settings, for a plan with -isolate: no settings of git, or of what
//     else runs outside of the isolation, are of the change.
//
// They are no commands for a person, so the usage does not have them.
func forTheAction(ctx context.Context, args []string, stderr io.Writer, check func(ctx context.Context, dir string) error) int {
	code, err := exitError, errors.New("want the directory of the root module and nothing else")
	if len(args) == 2 {
		code, err = exitRefused, check(ctx, args[1])
	}
	if err != nil {
		logline.Printf(stderr, "tfbraid "+args[0]+": ", "%v", err)
		return code
	}
	return exitOK
}

func plan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("plan", `plan [options]

Shows what a change would write, what its plan depends on, and whether another
transaction is in the way. It reserves nothing and changes nothing.

The change is the commit -head, merged into -base. Uncommitted changes are not
part of it. Without a coordinator, no conflicts are forecast.`, stdout, stderr)
	var opt tx.PlanOptions
	c.change(&opt)
	apart := c.isolate()
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		// Before anything else: nothing of this runs without what was asked for.
		var err error
		if opt.Isolate, err = apart(); err != nil {
			return report.Report{}, err
		}
		if err := checkChange(&opt); err != nil {
			return report.Report{}, err
		}
		if opt.Isolate != nil {
			if err := tx.CheckSettings(ctx, opt.Dir, opt.Base); err != nil {
				return c.refused(err) // a finding for a base whose name is not clear
			}
		}
		if err := c.configure(ctx, opt.Dir, opt.Base, &opt.Engine, nil); err != nil {
			return c.refused(err)
		}
		if opt.Isolate != nil && opt.Isolate.Keys != nil && strings.HasPrefix(*c.where, "gcs:") {
			// They are of AWS, and the engine is given the variables of Google
			// as they are. So nothing would keep the coordinator from it.
			return report.Report{}, errors.New("-isolate-credentials is for AWS alone, and the coordinator is in Google Cloud Storage: " +
				"the engine would have the credentials of Google that the job has, and the code of the change could read the coordinator with them")
		}
		if err := c.azureApart(opt.Isolate); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, false)
		if err != nil {
			return c.refused(err) // a finding for credentials of the repository
		}
		if store != nil {
			defer store.Close()
			opt.Coordinator = store
		}
		if opt.Isolate != nil && opt.Isolate.Keys != nil {
			if err := c.refusedToEngine(ctx, opt.Isolate.Keys); err != nil {
				return report.Report{}, err
			}
		}
		opt.Strict = c.strict
		opt.Observe, opt.ObserveWrites, opt.Enforce = c.observe, c.observeWrites, c.enforce
		return tx.Plan(ctx, opt)
	})
}

func apply(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("apply", `apply [options]

Plans the change again, reserves what it writes and reads, applies it in a
private workspace, and merges the result into the shared state. Other changes
that do not conflict can be applied at the same time.

The reservation stays until "tfbraid land", which follows the merge of the pull
request. Until then no other change can touch what this one wrote.

An approval is of a plan and of the commit that it was made of. With -digest,
give that commit with -head, by its full ID: the report of the plan has it as
head_sha, and its comment shows it beside the digest. A branch or another name
is refused, because it can stand for another commit by now.

Without -digest and -auto-approve it plans the change and shows the plan, with
the commit and the digest to approve, and reserves and applies nothing: the
exit code is 3. -digest and -auto-approve exclude each other.`, stdout, stderr)
	var opt tx.ApplyOptions
	c.change(&opt.PlanOptions)
	c.flags.StringVar(&opt.Digest, "digest", "", "apply only if the plan has this `digest`, as printed by plan: the plan that was approved. "+
		"It is the digest of one commit, which -head has to name by its full ID")
	c.flags.BoolVar(&opt.AutoApprove, "auto-approve", false, "apply whatever the plan is now, of whatever commit -head stands for; not together with -digest")
	spanVar(c.flags, &opt.Wait, "wait", true, "how long to queue while another transaction is in the way, as a `time` such as 15m or 1d (default: not at all)")
	c.flags.BoolVar(&opt.AllowUntestedEngine, "allow-untested-engine", false, "apply with an engine newer than any that tfbraid was tested with")
	c.flags.StringVar(&opt.TxID, "tx", "", "continue the partial transaction with this `id` (default: the partial one of -pr)")
	c.keep(&opt.KeepState)
	opt.Registry = registry.DefaultOptions()
	spanVar(c.flags, &opt.Registry.Lease, "lease", false, "how long this process may be silent before others take it for dead and it needs recover, as a `time` such as 5m or 1d")
	actor := c.actor("who asks, as `kind:name` with kind human, agent, or system")
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		if err := checkChange(&opt.PlanOptions); err != nil {
			return report.Report{}, err
		}
		var err error
		if opt.Actor, err = parseActor(*actor); err != nil {
			return report.Report{}, err
		}
		if opt.Registry.Lease < time.Second {
			return report.Report{}, errors.New("-lease must be at least 1s")
		}
		if opt.Digest != "" && opt.AutoApprove {
			return report.Report{}, tx.ErrDigestAndAuto
		}
		// Before the configuration of the base commit is read and before
		// the coordinator is opened, which can create a file or a key.
		if rep, refused := opt.RefuseHead(ctx); refused {
			return rep, nil
		}
		trace.From(ctx).Approved(opt.Digest)
		if err := c.configure(ctx, opt.Dir, opt.Base, &opt.Engine, &opt.AllowUntestedEngine); err != nil {
			return c.refused(err)
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return c.refused(err) // a finding for credentials of the repository
		}
		defer store.Close()
		opt.Coordinator = store
		opt.Strict = c.strict
		opt.Observe, opt.ObserveWrites, opt.Enforce = c.observe, c.observeWrites, c.enforce
		return tx.Apply(ctx, opt)
	})
}

func land(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("land", `land [options] [<transaction>]

Ends a transaction after its pull request is merged: brings the outputs that
depend on its changes up to date, and releases its reservation. Run it in the
root module, checked out at the base branch with the merge: the commit that is
checked out is recorded, and a later plan needs a base commit that contains it.
Where that is not the base branch, -base names the commit to record.

It refuses a transaction whose apply did not finish (PARTIAL), and one whose
change is not in that commit or the history before it. Where the clone lacks
the commits to tell, it says so and lands; with -checked it refuses that
landing, too. -unfinished and -unmerged land all the same, and -unmerged is
not given together with -checked.

-checked also refuses a commit that does not follow the base commit of the
apply, as a branch from before the change, and the landing of a rollback
that applied the base branch as it was on a commit that has all of the
change which it undid. Where the clone cannot tell that, it lands, and the
report has a note. Which branch is the base branch, the caller says: the
commit that a rollback applied passes before it is merged.

For a transaction that has landed already, it changes nothing but that record,
if this run names another commit than the one that was recorded: that is how a
landing in the wrong checkout is put right. With -checked the record moves
only to a commit that a first landing with -checked would record.`, stdout, stderr)
	opt := tx.LandOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.engine(&opt.Engine)
	c.flags.StringVar(&opt.PRRef, "pr", "", "land the transaction of this pull request, such as owner/repo#12")
	c.leaveLFS = &opt.LeaveLFS
	c.flags.BoolVar(&opt.SkipOutputs, "skip-outputs", false, "release without bringing outputs up to date")
	c.flags.StringVar(&opt.Base, "base", "", "record this `commit` as the one of the base branch that has the change, such as origin/main after a fetch (default: HEAD, what is checked out)")
	c.flags.BoolVar(&opt.Unfinished, "unfinished", false, "land a PARTIAL transaction as it is, with what its apply did not finish left undone")
	c.flags.BoolVar(&opt.Unmerged, "unmerged", false, "land although the base branch does not have the change that was applied, as when it was merged with edits")
	c.flags.BoolVar(&opt.Checked, "checked", false, "refuse the landing where this clone cannot tell whether the base branch has the change, as without the commit that was applied, and a commit that does not follow the base of the apply; for a job that nobody watches")
	actor := c.actor("who runs this, as `kind:name` with kind human, agent, or system, for the record of the transaction")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		if len(rest) == 1 {
			opt.TxID = rest[0]
		}
		if opt.TxID == "" && opt.PRRef == "" {
			return report.Report{}, errors.New("name the transaction, or its pull request with -pr")
		}
		var err error
		if opt.Actor, err = parseActor(*actor); err != nil {
			return report.Report{}, err
		}
		if err := c.configure(ctx, opt.Dir, cmp.Or(opt.Base, "HEAD"), &opt.Engine, nil); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		opt.Coordinator = store
		return tx.Land(ctx, opt)
	})
}

func status(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("status", `status [options]

Lists the transactions that hold a reservation or wait for one.

With -actor or -pr it lists the transactions of one actor or of one pull
request instead, those that have ended since -since among them. An actor is
found in the transactions that it started, and in those for which it ran
recover or recover -release. It is whatever the job said with -actor, which is
no proof of who ran it: what an approval bound is in "tfbraid show".`, stdout, stderr)
	dir := c.flags.String("dir", ".", "root module `directory`: without -coordinator, its repository and backend say where the coordinator is")
	actorOf := c.flags.String("actor", "", "list the transactions of this actor, as `kind:name`, compared as it is")
	pr := c.flags.String("pr", "", "list the transactions of this pull request, such as owner/repo#12")
	since := span(28 * day)
	c.flags.Var(&since, "since", "with -actor or -pr: how far back to list what has ended, as a `time` up to now such as 28d or 72h")
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		query := *actorOf != "" || *pr != ""
		given, empty := false, ""
		c.flags.Visit(func(f *flag.Flag) {
			given = given || f.Name == "since"
			// An empty value, as of a variable that is not set, asks for
			// nobody; it must not be answered with everybody's list.
			if (f.Name == "actor" || f.Name == "pr") && f.Value.String() == "" {
				empty = f.Name
			}
		})
		if empty != "" {
			return report.Report{}, fmt.Errorf("-%s is empty: give a value, or leave the option out", empty)
		}
		if given && !query {
			return report.Report{}, errors.New("-since goes with -actor or -pr: without them status lists what holds or waits, however old")
		}
		if *actorOf != "" {
			if _, err := parseActor(*actorOf); err != nil {
				return report.Report{}, err
			}
		}
		if err := c.configure(ctx, *dir, "HEAD", nil, nil); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		now := time.Now()
		if query {
			return tx.List(ctx, tx.ListOptions{Coordinator: store, Actor: *actorOf, PRRef: *pr, Since: now.Add(-time.Duration(since)), Now: now, Log: c.stderr})
		}
		return tx.Status(ctx, store, c.strict, now)
	})
}

func recoverTx(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("recover", `recover [options] <transaction>
  tfbraid recover -forget-base [options]

Deals with a transaction whose process stopped during the apply. It changes no
real resource: it reads the resources of the transaction again, imports what
was created with a recorded ID, and writes that to the state. Then the
transaction is COMMITTED, or PARTIAL if applying its change again has to
finish it. What may exist without a recorded ID is left to a person.

With -state and the file that an apply with -keep-state wrote when the backend
refused the state, nothing is read again: what the transaction wrote is taken
from the file, which is removed when the transaction has ended.

Run it in the initialized root module. The commits of the transaction must be
in the repository.

With -forget-base and no transaction it does something else, and only that: it
removes from the coordinator every commit of the base branch that a landing
recorded. That is for a person, when plans are refused with STALE_BASE for a
record that no fetch and no second "tfbraid land" can put right. Until the
next landing, a base commit that is older than what has landed is not noticed.`, stdout, stderr)
	opt := tx.RecoverOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.engine(&opt.Engine)
	c.inputs(&opt.Inputs, &opt.DefaultInputs)
	c.flags.BoolVar(&opt.Show, "show", false, "only show what is recorded about the transaction")
	c.flags.BoolVar(&opt.Release, "release", false, "end the transaction and free what it reserved, without looking at anything; only after the state is known to match the real resources")
	c.flags.StringVar(&opt.State, "state", "", "take what the transaction wrote from this `file`, the state that its apply kept with -keep-state, instead of reading the resources again")
	c.flags.StringVar(&opt.Base, "base", "", "the `commit` of the base branch, such as origin/main after a fetch: needed if the state was moved to another backend since the transaction was applied. "+
		"The work tree must have its backend configuration, and "+config.Path+" is read from it (default: HEAD, for the file alone). "+
		"Of the file, \"lfs: leave\" counts only as this commit and the base commit of the transaction have it, and never from HEAD")
	actor := c.actor("who runs this, as `kind:name` with kind human, agent, or system, for the record of the transaction")
	forgetBase := c.flags.Bool("forget-base", false, "remove every commit of the base branch that a landing recorded, and recover no transaction; for a person, only when STALE_BASE cannot be mended otherwise")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		if *forgetBase {
			// Apart from the recovery of a transaction: nothing of it runs.
			if len(rest) != 0 || opt.Show || opt.Release || opt.State != "" || opt.Base != "" {
				return report.Report{}, errors.New("-forget-base is about no transaction: it goes with no transaction and with none of -show, -release, -state, and -base")
			}
			if err := c.configure(ctx, opt.Dir, "HEAD", nil, nil); err != nil {
				return report.Report{}, err
			}
			store, err := c.coordinator(ctx, true)
			if err != nil {
				return report.Report{}, err
			}
			defer store.Close()
			return tx.ForgetBase(ctx, tx.ForgetBaseOptions{Coordinator: store, Log: stderr})
		}
		if len(rest) != 1 {
			return report.Report{}, errors.New("name the transaction")
		}
		opt.TxID = rest[0]
		var err error
		if opt.Actor, err = parseActor(*actor); err != nil {
			return report.Report{}, err
		}
		if err := c.configure(ctx, opt.Dir, cmp.Or(opt.Base, "HEAD"), &opt.Engine, nil); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		opt.Coordinator = store
		return tx.Recover(ctx, opt)
	})
}

func rollback(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("rollback", `rollback [options] <transaction>

Undoes what a transaction wrote, as a transaction of its own: it applies the
configuration that the base branch has without the change of the transaction,
with the reservation and the approval of any apply. Without -digest and
-auto-approve it plans the rollback and shows it, with the digest to approve.
-digest and -auto-approve exclude each other.

It refuses while a later transaction reads or changes what the transaction
wrote: roll those back first, the newest first. It refuses a write that cannot
be undone, and one that can only be undone with a loss unless -accept-loss
names it.

If the base branch has the change, the report names a commit, the base branch
without the change, which the base branch then needs. A transaction that is
applied and not merged is taken over with its reservation, and the base branch
is applied as it is. Afterwards the report says what is not in the state as it
was before the transaction. The rollback keeps its reservation until "tfbraid
land".

Run it in the initialized root module. The commits of the transaction must be
in the repository.`, stdout, stderr)
	opt := tx.RollbackOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.flags.StringVar(&opt.Base, "base", "HEAD", "`commit` of the base branch as it is now")
	c.engine(&opt.Engine)
	c.inputs(&opt.Inputs, &opt.DefaultInputs)
	c.leaveLFS = &opt.LeaveLFS
	c.flags.StringVar(&opt.Digest, "digest", "", "apply only if the plan of the rollback has this `digest`, as an earlier run printed it: the plan that was approved")
	c.flags.BoolVar(&opt.AutoApprove, "auto-approve", false, "apply whatever the plan of the rollback is now; not together with -digest")
	c.flags.Func("accept-loss", "undo the write of this resource `address` although that loses something, such as the data or the ID of an object "+
		"that is created again; may be given more than once", func(address string) error {
		opt.AcceptLoss = append(opt.AcceptLoss, address)
		return nil
	})
	spanVar(c.flags, &opt.Wait, "wait", true, "how long to queue while another transaction is in the way, as a `time` such as 15m or 1d (default: not at all)")
	c.flags.BoolVar(&opt.AllowUntestedEngine, "allow-untested-engine", false, "apply with an engine newer than any that tfbraid was tested with")
	c.keep(&opt.KeepState)
	actor := c.actor("who asks, as `kind:name` with kind human, agent, or system")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		if len(rest) != 1 {
			return report.Report{}, errors.New("name the transaction")
		}
		opt.TxID = rest[0]
		if opt.Digest != "" && opt.AutoApprove {
			return report.Report{}, tx.ErrDigestAndAuto
		}
		var err error
		if opt.Actor, err = parseActor(*actor); err != nil {
			return report.Report{}, err
		}
		trace.From(ctx).Approved(opt.Digest)
		if err := c.configure(ctx, opt.Dir, opt.Base, &opt.Engine, &opt.AllowUntestedEngine); err != nil {
			return c.refused(err)
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return c.refused(err) // a finding for credentials of the repository
		}
		defer store.Close()
		opt.Coordinator = store
		opt.Strict = c.strict
		opt.Observe, opt.ObserveWrites, opt.Enforce = c.observe, c.observeWrites, c.enforce
		return tx.Rollback(ctx, opt)
	})
}

func reconcile(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("reconcile", `reconcile [options]

Compares the state, the configuration of the base branch, and the real
resources with one full plan, at a moment of its own choosing: what a
transaction holds, or released while the plan was made, is left out.

Where the state is not as a resource really is, it brings the state up to
date. That changes no resource. Where a resource is not as the configuration
wants it, it reports, with exit code 4: change the configuration, or apply it
with -apply. Each difference is reported with its likely cause: a
transaction, or a change from outside. Outputs that read what was compared
are brought up to date where no resource has to change for it. The log
position that was compared is recorded, with what was found.

With -apply, the base branch is applied where a resource is not as it wants
it, as one transaction with the reservation and the approval of any apply.
What a transaction holds is left out. Without -digest and -auto-approve the
repair is planned and shown, with the digest to approve, and the exit code
is 3. -digest and -auto-approve exclude each other.

An entry stays, with exit code 4, where the base branch gives the provider of a
resource other settings than it was last read with, and the object may be where
it looked before. Look there first. -accept-loss then lets the state follow what
the base branch finds.

If too many of the transactions that landed were at fault for a difference, it
switches strict mode on, with exit code 4: see "tfbraid mode -help".

Run it in the initialized root module, in a checkout of the base branch, on a
schedule and after a transaction was recovered.`, stdout, stderr)
	opt := tx.ReconcileOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.flags.StringVar(&opt.Base, "base", "HEAD", "`commit` of the base branch, whose configuration is compared")
	c.engine(&opt.Engine)
	c.inputs(&opt.Inputs, nil)
	c.leaveLFS = &opt.LeaveLFS
	c.flags.BoolVar(&opt.DryRun, "dry-run", false, "only report: reserve nothing, leave the state as it is, and record nothing")
	c.flags.BoolVar(&opt.Apply, "apply", false, "apply the base branch where a resource is not as its configuration wants it; "+
		"without -digest and -auto-approve, only plan that and print the digest")
	c.flags.StringVar(&opt.Digest, "digest", "", "with -apply: apply only if the plan of the repair has this `digest`, as an earlier run printed it: the plan that was approved")
	c.flags.BoolVar(&opt.AutoApprove, "auto-approve", false, "with -apply: apply whatever the plan of the repair is now; not together with -digest")
	c.flags.BoolVar(&opt.AllowUntestedEngine, "allow-untested-engine", false, "with -apply: apply with an engine newer than any that tfbraid was tested with")
	c.flags.Func("accept-loss", "for a resource `address` whose entry the run keeps because its object may be where the provider looked before: "+
		"believe what the base branch finds, and let the state follow. Repeat it for each. Look for the object first", func(address string) error {
		opt.AcceptLoss = append(opt.AcceptLoss, address)
		return nil
	})
	// With -apply the repair is an apply, and a backend that refuses its state
	// loses what it loses for an apply. Nothing else of the run is kept: it
	// changes no resource.
	c.keep(&opt.KeepState)
	actor := c.actor("with -apply or -accept-loss: who asks, as `kind:name` with kind human, agent, or system")
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		switch {
		case opt.Apply && opt.DryRun:
			return report.Report{}, errors.New("-apply and -dry-run exclude each other: a dry run changes nothing")
		case !opt.Apply && (opt.Digest != "" || opt.AutoApprove):
			return report.Report{}, errors.New("-digest and -auto-approve approve what -apply does: give -apply with them")
		case opt.Digest != "" && opt.AutoApprove:
			return report.Report{}, tx.ErrDigestAndAuto
		case !opt.Apply && opt.KeepState != "":
			// The option, not yet the setting of the file, which is for
			// every command that applies and says nothing about this run.
			return report.Report{}, errors.New("-keep-state is for the state of what -apply applies: give -apply with it")
		}
		var err error
		if opt.Actor, err = parseActor(*actor); err != nil {
			return report.Report{}, err
		}
		trace.From(ctx).Approved(opt.Digest)
		if err := c.configure(ctx, opt.Dir, opt.Base, &opt.Engine, &opt.AllowUntestedEngine); err != nil {
			return c.refused(err)
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return c.refused(err) // a finding for credentials of the repository
		}
		defer store.Close()
		opt.Coordinator = store
		opt.Strict = c.strict
		opt.Observe, opt.ObserveWrites, opt.Enforce = c.observe, c.observeWrites, c.enforce
		return tx.Reconcile(ctx, opt)
	})
}

func mode(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("mode", `mode [options]
  tfbraid mode aggressive -actor human:<name> -reason <why> [options]

Shows whether reservations are made in strict mode, who or what switched it,
and the drift repair rate that the next switch is decided by. It only reads.

Reconcile switches strict mode on when 1% or more of the changes that landed
in 28 days, and at least 100 did, were found to have caused drift. It stays on
until a person has looked at them and switches back with "mode aggressive". From
then on only changes that land later count. "mode: strict" in `+config.Path+`
of the base branch keeps strict mode on, whatever this command says.`, stdout, stderr)
	dir := c.flags.String("dir", ".", "root module `directory`: without -coordinator, its repository and backend say where the coordinator is")
	opt := tx.ModeOptions{Log: stderr}
	c.flags.StringVar(&opt.Reason, "reason", "", "with aggressive: `why` strict mode can end, in one line. It is kept in the coordinator, and reports show it")
	// Who decides this is said, and not guessed from who is logged in. On
	// GitHub it is who started the workflow, if that is a person: a bot is
	// an agent (defaultActor), and no agent switches, so there is no default
	// then and the error says what to give.
	byDefault := ""
	if os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("GITHUB_ACTOR") != "" {
		if who := defaultActor(os.Getenv); strings.HasPrefix(who, "human:") {
			byDefault = who
		}
	}
	actor := c.flags.String("actor", byDefault, "with aggressive: who switches, as `human:name`; required outside of GitHub Actions, and where a bot started the workflow")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		var err error
		c.switches = len(rest) == 1
		switch {
		case c.switches && rest[0] != "aggressive":
			return report.Report{}, fmt.Errorf("mode %q: only \"aggressive\" can be switched to. To have strict mode, put \"mode: strict\" into %s of the base branch", rest[0], config.Path)
		case !c.switches && opt.Reason != "":
			return report.Report{}, errors.New("-reason is why strict mode ends: give it with \"tfbraid mode aggressive\"")
		}
		// Only a switch has an actor, and only a person switches: said here,
		// before a setting is read or the coordinator is opened, in the words
		// that the registry has for whoever calls it (registry.ErrNotAPerson).
		// What is no actor at all is refused in the same words: "agent:claude"
		// is no example for this command.
		if c.switches {
			if opt.Actor, err = switcher(*actor); err != nil {
				return report.Report{}, err
			}
		}
		if err := c.configure(ctx, *dir, "HEAD", nil, nil); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		opt.Coordinator, opt.Strict = store, c.strict
		if c.switches {
			return tx.SwitchBack(ctx, opt)
		}
		return tx.ShowMode(ctx, opt)
	})
}
