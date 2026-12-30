package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
)

const fakeEnv = "TFBRAID_TEST_FAKE"

// With applierEnv set, the test binary is a process that applies with that
// engine in the directory that the variable names, as tfbraid does.
const applierEnv = "TFBRAID_TEST_APPLIER"

func applier(dir string) {
	os.Unsetenv(applierEnv)
	noGuardShell()
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt)
	d, err := Open(context.Background(), os.Args[0], dir)
	if err == nil {
		err = d.Warning(func(what string) { fmt.Println("warning:", what) }).Apply(ctx, "plan", nil)
	}
	fmt.Printf("stopped: %q\n", Stopped(err))
	os.Exit(0)
}

// The test binary doubles as an engine whose behavior fakeEnv selects.
func TestMain(m *testing.M) {
	if dir, ok := os.LookupEnv(applierEnv); ok {
		applier(dir)
	}
	mode, ok := os.LookupEnv(fakeEnv)
	if !ok {
		os.Exit(m.Run())
	}
	if os.Args[1] == "version" {
		fmt.Println("OpenTofu v1.13.11\non linux_amd64")
		os.Exit(0)
	}
	switch mode {
	case "args":
		wd, _ := os.Getwd()
		json.NewEncoder(os.Stderr).Encode(map[string]any{"args": os.Args[1:], "dir": wd, "env": os.Environ()})
	case "crash":
		fmt.Println(`{"type":"version"}`)
		fmt.Println(`{"type":"diagnostic","diagnostic":{"severity":"warning","summary":"Old"}}`)
		fmt.Println(`{"type":"diagnostic","diagnostic":{"severity":"error","summary":"Bad","detail":"Very","range":{"filename":"a.tf","start":{"line":7}}}}`)
		fmt.Println("panic: oh")
	case "says":
		// What an engine prints when an import fails, and how it ends.
		fmt.Println(`x.y: Importing from ID "the-id"...`)
		fmt.Fprint(os.Stderr, os.Getenv(fakeEnv+"_SAYS"))
		if os.Getenv(fakeEnv+"_STATUS") == "2" {
			os.Exit(2)
		}
	case "noeol":
		// Ends without a line break after its last line.
		fmt.Print(`{"type":"apply_start","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		os.Exit(0)
	case "holds":
		// Something that it started keeps its output open when it has ended,
		// and reports a start only then. It ends as its status says.
		child := exec.Command("sh", "-c", `sleep 2; echo '{"type":"apply_start","hook":{"resource":{"addr":"x.late"},"action":"create"}}'; sleep 28`)
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			panic(err)
		}
		fmt.Println(`{"type":"apply_start","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		if os.Getenv(fakeEnv+"_STATUS") == "1" {
			os.Exit(1)
		}
		os.Exit(0)
	case "silent":
		// Reports a creation that failed, and ends with a status of its own
		// without the error that an engine prints at its end.
		fmt.Println(`{"type":"apply_start","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
	case "killed":
		// The same, and then its process is killed.
		fmt.Println(`{"type":"apply_start","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		os.Stdout.Sync()
		if self, err := os.FindProcess(os.Getpid()); err == nil {
			self.Kill()
			time.Sleep(time.Minute)
		}
	case "stopped", "halted":
		// Is told to stop by someone else between two creations that fail, and
		// says so when it is, or only at its end.
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		if mode == "stopped" {
			fmt.Println(`{"@level":"info","@message":"Stopping operation...","type":"log"}`)
		}
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.b"},"action":"create"}}`)
		fmt.Println(`{"type":"diagnostic","diagnostic":{"severity":"error","summary":"execution halted"}}`)
	case "quiet":
		// Fails two creations, the second after it was interrupted, and never
		// says that it was told to stop.
		interrupted := make(chan os.Signal, 1)
		signal.Notify(interrupted, os.Interrupt)
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.a"},"action":"create"}}`)
		os.Stdout.Sync()
		<-interrupted
		fmt.Println(`{"type":"apply_errored","hook":{"resource":{"addr":"x.b"},"action":"create"}}`)
		fmt.Println(`{"type":"diagnostic","diagnostic":{"severity":"error","summary":"no"}}`)
	case "counts":
		// Reports the creation of an object, starts something that lives as
		// long as it does itself, as a provider, and writes a line for every
		// interrupt that it gets. It ends when the file "end" is there.
		interrupted := make(chan os.Signal, 10)
		signal.Notify(interrupted, os.Interrupt)
		child := exec.Command("sh", "-c", `trap "" INT; kill -TTIN $$; echo alive >asked; exec sleep 60`)
		if err := child.Start(); err != nil {
			panic(err)
		}
		os.WriteFile("pids", fmt.Appendf(nil, "%d %d", os.Getpid(), child.Process.Pid), 0o600)
		for {
			select {
			case <-interrupted:
				f, _ := os.OpenFile("interrupts", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
				fmt.Fprintln(f, "interrupted")
				f.Close()
			case <-time.After(20 * time.Millisecond):
				if _, err := os.Stat("end"); err == nil {
					if _, err := os.Stat("leave"); err != nil {
						child.Process.Kill()
					}
					fmt.Println(`{"type":"diagnostic","diagnostic":{"severity":"error","summary":"execution halted"}}`)
					os.Exit(1)
				}
			}
		}
	case "slow":
		interrupted := make(chan os.Signal, 1)
		signal.Notify(interrupted, os.Interrupt)
		os.WriteFile("started", nil, 0o600)
		<-interrupted
		os.WriteFile("cleaned-up", nil, 0o600)
	}
	os.Exit(1)
}

func openFake(t *testing.T, mode string, env ...string) *Dir {
	t.Helper()
	t.Setenv(fakeEnv, mode)
	d, err := Open(context.Background(), os.Args[0], t.TempDir(), env...)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestParseVersion(t *testing.T) {
	tests := []struct {
		out, want string
		untested  bool
	}{
		{"Terraform v1.6.0\non linux_amd64", "terraform 1.6.0", false},
		{"Terraform v1.17.99", "terraform 1.17.99", false},
		{"Terraform v1.18.0-beta1", "terraform 1.18.0-beta1", true},
		{"Terraform v2.0.0", "terraform 2.0.0", true},
		{"some wrapper says hello\nOpenTofu v1.13.0", "opentofu 1.13.0", false},
		{"OpenTofu v1.14.0", "opentofu 1.14.0", true},
	}
	for _, tt := range tests {
		kind, v, err := parseVersion(tt.out)
		if err != nil {
			t.Errorf("%q: %v", tt.out, err)
			continue
		}
		d := &Dir{Kind: kind, Version: v}
		if d.String() != tt.want || d.Untested() != tt.untested {
			t.Errorf("%q: %s, untested %t", tt.out, d, d.Untested())
		}
	}
	for _, out := range []string{"", "Terraform v1.5.7", "Pulumi v3.0.0"} {
		if _, _, err := parseVersion(out); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: err = %v, want ErrUnsupported", out, err)
		}
	}
}

func TestCheckArgs(t *testing.T) {
	for _, ok := range []string{
		"TF_CLI_ARGS_plan=-var-file=prod.tfvars -var 'a=b' --parallelism=5", "TF_CLI_ARGS=",
		"TF_CLI_ARGS=-var-file=x", "TF_CLI_ARGS_plan=-parallelism=5", "TF_CLI_ARGS=-no-color",
		`TF_CLI_ARGS_apply='-no-color' "-compact-warnings" -input=false -lock-timeout=10s`,
		"TF_CLI_ARGS_import=-var n=1 -var-file x.tfvars",
		// Not variables that an engine reads.
		"TF_CLI_ARGSX=-target=a", "TF_VAR_x=-target=a", "MY_TF_CLI_ARGS=-force",
	} {
		if err := checkArgs([]string{ok}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"TF_CLI_ARGS_plan=-target=a.b", "TF_CLI_ARGS=--target a.b", `TF_CLI_ARGS_plan="-refresh=false"`,
		"TF_CLI_ARGS_plan=-var a=b -destroy", "TF_CLI_ARGS_plan=-some-future-option",
		// The commands that write, and the one that sets up a private workspace.
		"TF_CLI_ARGS_state_push=-force", "TF_CLI_ARGS_apply=-target=x", "TF_CLI_ARGS_apply=-no-color -replace=a.b",
		"TF_CLI_ARGS_import=-state=other.tfstate", "TF_CLI_ARGS_init=-backend-config=path=x",
		// A command that tfbraid does not run today.
		"TF_CLI_ARGS_destroy=-auto-approve",
		// The state lock, for every command or for one.
		"TF_CLI_ARGS=-lock=false", "TF_CLI_ARGS_state_push=-lock=false", "TF_CLI_ARGS_apply=-lock=false",
		// What the engines take for an option after they have split the value.
		`TF_CLI_ARGS_plan=\-target=a`, `TF_CLI_ARGS_plan="\-target=a"`, `TF_CLI_ARGS_plan=''-target=a`,
		`TF_CLI_ARGS_plan=-tar\get=a`, `TF_CLI_ARGS_plan=-"target"=a`, `TF_CLI_ARGS_plan=-lock'=false'`,
		"TF_CLI_ARGS_plan=--", "TF_CLI_ARGS_plan=-var a=b -",
		// Windows finds this one.
		"tf_cli_args_Plan=-target=a",
	} {
		if err := checkArgs([]string{bad}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// The error must say which variable to change, and what in it.
func TestOptionsOfTheEnvironmentAreRefused(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, err error, variable, option string) {
		t.Helper()
		var ran *Error
		if err == nil || errors.As(err, &ran) {
			// Not the error: the fake engine prints its whole environment.
			t.Fatal("the engine ran")
		}
		if !strings.Contains(err.Error(), variable+" contains "+option+",") {
			t.Errorf("err = %v, want it to name %s and %s", err, variable, option)
		}
	}
	t.Run("of the process", func(t *testing.T) {
		t.Setenv(fakeEnv, "args")
		t.Setenv("TF_CLI_ARGS_state_push", "-lock-timeout=1s -force")
		_, err := Open(ctx, os.Args[0], t.TempDir())
		refused(t, err, "TF_CLI_ARGS_state_push", "-force")
	})
	t.Run("given to Open", func(t *testing.T) {
		t.Setenv(fakeEnv, "args")
		_, err := Open(ctx, os.Args[0], t.TempDir(), "TF_CLI_ARGS_apply=-target=x")
		refused(t, err, "TF_CLI_ARGS_apply", "-target")
	})
	// No command runs with a variable that came after Open, either.
	d := openFake(t, "args")
	file := filepath.Join(t.TempDir(), "file")
	t.Run("state push", func(t *testing.T) {
		err := d.With("TF_CLI_ARGS_state_push=-force").StatePush(ctx, file)
		refused(t, err, "TF_CLI_ARGS_state_push", "-force")
	})
	t.Run("apply", func(t *testing.T) {
		err := d.With("TF_CLI_ARGS_apply=-target=x").Apply(ctx, file, nil)
		refused(t, err, "TF_CLI_ARGS_apply", "-target")
	})
	t.Run("lock", func(t *testing.T) {
		err := d.With("TF_CLI_ARGS=-lock=false").StatePush(ctx, file)
		refused(t, err, "TF_CLI_ARGS", "-lock")
	})
	t.Run("import", func(t *testing.T) {
		err := d.With("TF_CLI_ARGS_import=-state=elsewhere").Import(ctx, "a.b", "id")
		refused(t, err, "TF_CLI_ARGS_import", "-state")
	})
}

// What is allowed reaches the engine as it was set: tfbraid does not edit the
// variables.
func TestOptionsOfTheEnvironmentArePassedOn(t *testing.T) {
	set := map[string]string{
		"TF_CLI_ARGS":            "-no-color",
		"TF_CLI_ARGS_plan":       "-var-file=x -parallelism=5 -no-color",
		"TF_CLI_ARGS_state_push": "-lock-timeout=10s",
	}
	for name, value := range set {
		t.Setenv(name, value)
	}
	d := openFake(t, "args", "TF_CLI_ARGS_import=-var-file=x")
	err := d.Plan(context.Background(), filepath.Join(t.TempDir(), "plan"), PlanOptions{})
	var failed *Error
	if !errors.As(err, &failed) {
		t.Fatal(err)
	}
	var got struct{ Env []string }
	if err := json.Unmarshal([]byte(failed.Output), &got); err != nil {
		t.Fatal(err)
	}
	set["TF_CLI_ARGS_import"] = "-var-file=x"
	for name, value := range set {
		if !slices.Contains(got.Env, name+"="+value) {
			t.Errorf("the engine did not get %s=%s", name, value)
		}
	}
}

func TestCommandLine(t *testing.T) {
	t.Setenv("TF_DATA_DIR", "/shared")
	d := openFake(t, "args", "TF_WORKSPACE=prod")
	out := filepath.Join(t.TempDir(), "plan")
	err := d.Plan(context.Background(), out, PlanOptions{Targets: []string{`a.b["x y"]`}})
	var failed *Error
	if !errors.As(err, &failed) {
		t.Fatal(err)
	}
	var got struct {
		Args, Env []string
		Dir       string
	}
	if err := json.Unmarshal([]byte(failed.Output), &got); err != nil {
		t.Fatal(err)
	}
	if want := "plan|-json|-out=" + out + `|-refresh=false|-lock-timeout=5m|-target=a.b["x y"]`; strings.Join(got.Args, "|") != want {
		t.Errorf("args = %q", got.Args)
	}
	if want, _ := filepath.EvalSymlinks(d.Path); got.Dir != want {
		t.Errorf("dir = %s, want %s", got.Dir, want)
	}
	env := strings.Join(got.Env, "\n")
	if strings.Contains(env, "TF_DATA_DIR") || !strings.Contains(env, "TF_WORKSPACE=prod") || !strings.Contains(env, "TF_INPUT=0") {
		// Only the engine's own variables: the rest of the environment of a
		// job has no place in its log.
		own := slices.DeleteFunc(slices.Clone(got.Env), func(v string) bool { return !strings.HasPrefix(v, "TF_") })
		t.Errorf("env = %q", own)
	}
}

func TestPlanRefusesEmptyTargets(t *testing.T) {
	d := openFake(t, "args")
	err := d.Plan(context.Background(), filepath.Join(t.TempDir(), "p"), PlanOptions{Targets: []string{}})
	if err == nil || !strings.Contains(err.Error(), "empty list") {
		t.Errorf("err = %v", err)
	}
}

func TestError(t *testing.T) {
	d := openFake(t, "crash")
	err := d.Plan(context.Background(), filepath.Join(t.TempDir(), "p"), PlanOptions{})
	var failed *Error
	if !errors.As(err, &failed) || len(failed.Diagnostics) != 1 || failed.Output != "panic: oh" {
		t.Fatalf("err = %#v", err)
	}
	if want := " plan: exit status 1\na.tf:7: Bad: Very\npanic: oh"; !strings.HasSuffix(err.Error(), want) {
		t.Errorf("message = %q", err)
	}
}

func TestCancelLetsTheEngineCleanUp(t *testing.T) {
	d := openFake(t, "slow")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer cancel()
		for range 1000 {
			if _, err := os.Stat(filepath.Join(d.Path, "started")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if err := d.Init(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.Path, "cleaned-up")); err != nil {
		t.Error("the engine was killed")
	}
}

// What the engines print on standard error, before they end with status 1,
// when the provider of an import has prepared it and then finds no object
// with the ID. Captured in December 2026 with a provider that was written for
// the purpose, whose objects are files: `import -input=false -no-color
// -lock-timeout=5m probe_thing.x alpha`, with no file alpha.
const (
	// Terraform 1.6.6, 1.15.9, 1.16.7, and 1.17.3 print the same.
	noObjectTerraform = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "probe_thing.x", the
provider detected that no object exists with the given id. Only pre-existing
objects can be imported; check that the id is correct and that it is
associated with the provider's configured region or endpoint, or use
"terraform apply" to create a new remote object for this resource.

`
	// OpenTofu 1.6.3 and 1.11.14.
	noObjectOpenTofu = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "probe_thing.x", the
provider detected that no object exists with the given id. Only pre-existing
objects can be imported; check that the id is correct and that it is
associated with the provider's configured region or endpoint, or use "tofu
apply" to create a new remote object for this resource.

`
	// OpenTofu 1.12.13 and 1.13.11.
	noObjectOpenTofuIdentity = `
Error: Cannot import non-existent remote object

While attempting to import an existing object to "probe_thing.x", the
provider detected that no object exists with the given id or identity. Only
pre-existing objects can be imported; check that the id or identity is
correct and that it is associated with the provider's configured region or
endpoint, or use "tofu apply" to create a new remote object for this
resource.

`
	// The same engines, for an address that the state has already.
	alreadyManaged = `
Error: Resource already managed by Terraform

Terraform is already managing a remote object for probe_thing.y. To import to
this address you must first remove the existing object from the state.

`
)

// An import that finds no object says so apart from every other failure:
// recover takes it for the proof that a create did not happen (DESIGN.md
// 13.7), so nothing else may pass for it.
func TestImportReportsThatThereIsNoObject(t *testing.T) {
	framed := "╷\n│ Error: Cannot import non-existent remote object\n│ \n│ While attempting to import an existing object to \"x.y\", the provider\n│ detected that no object exists with the given id.\n╵\n"
	tests := []struct {
		name, says, status string
		want               bool
	}{
		{"Terraform", noObjectTerraform, "1", true},
		{"OpenTofu", noObjectOpenTofu, "1", true},
		{"OpenTofu with identities", noObjectOpenTofuIdentity, "1", true},
		{"with the frame of a terminal", framed, "1", true},
		{"after a warning", "\nWarning: Provider development overrides are in effect\n\nThe following overrides are set.\n" + noObjectTerraform, "1", true},

		{"the address is in the state", alreadyManaged, "1", false},
		{"a second error beside it", noObjectTerraform + "\nError: Failed to save the state\n\nThe lock was lost.\n", "1", false},
		{"twice, which no import of one object prints", noObjectTerraform + noObjectTerraform, "1", false},
		{"another status", noObjectTerraform, "2", false},
		{"the words in the text of another error", "\nError: Cannot import\n\nThe provider said: Error: Cannot import non-existent remote object\n", "1", false},
		{"the words as the start of a longer heading", "\nError: Cannot import non-existent remote object types\n", "1", false},
		{"an error of the provider", "\nError: reading IAM Role (alpha): couldn't find resource\n\n", "1", false},
		{"nothing printed", "", "1", false},
	}
	for _, tt := range tests {
		d := openFake(t, "says", fakeEnv+"_SAYS="+tt.says, fakeEnv+"_STATUS="+tt.status)
		err := d.Import(context.Background(), "x.y", "the-id")
		var failed *Error
		if !errors.As(err, &failed) || !strings.Contains(failed.Output, "Importing from ID") {
			t.Fatalf("%s: err = %#v", tt.name, err)
		}
		if got := errors.Is(err, ErrNoObject); got != tt.want {
			t.Errorf("%s: no object: %t, want %t\n%v", tt.name, got, tt.want, err)
		}
	}
}

// TestFind: hashicorp/setup-terraform and opentofu/setup-opentofu put a
// wrapper script under the name of the engine and the engine beside it, with
// "-bin" added. A bare name must lead to the engine.
func TestFind(t *testing.T) {
	// The fake engine of this test binary, and a wrapper that is not one.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const wrapper = "#!/bin/sh\necho '[command]terraform-bin' \"$@\"\necho 'Terraform v0.0.0'\nexit 1\n"
	install := func(t *testing.T, dir string, files ...string) {
		t.Helper()
		for _, name := range files {
			path := filepath.Join(dir, strings.TrimSuffix(name, "!"))
			var err error
			switch {
			case strings.HasSuffix(path, "-bin") && !strings.HasSuffix(name, "!"):
				err = os.Symlink(self, path)
			case strings.HasSuffix(name, "!"): // there, but not to be run
				err = os.WriteFile(path, []byte("data"), 0o644)
			default:
				err = os.WriteFile(path, []byte(wrapper), 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name   string
		first  []string // files of the first directory in PATH; "!" marks one that cannot be run
		second []string
		binary string // what is asked for; "first/" and "second/" stand for the directories
		want   string // "" for an error
	}{
		{"behind the wrapper", []string{"terraform", "terraform-bin"}, nil, "terraform", "first/terraform-bin"},
		{"behind the wrapper of the other engine", []string{"tofu", "tofu-bin", "terraform-bin"}, nil, "tofu", "first/tofu-bin"},
		{"no wrapper", []string{"terraform"}, nil, "terraform", "first/terraform"},
		{"a file of that name that cannot be run", []string{"terraform", "terraform-bin!"}, nil, "terraform", "first/terraform"},
		{"a directory of that name", []string{"terraform", "terraform-bin/"}, nil, "terraform", "first/terraform"},
		// Only beside the file that PATH gives: another directory may hold
		// another version.
		{"the engine of another directory", []string{"terraform"}, []string{"terraform", "terraform-bin"}, "terraform", "first/terraform"},
		{"the wrapper in the second directory", []string{"tofu"}, []string{"terraform", "terraform-bin"}, "terraform", "second/terraform-bin"},
		{"only the engine behind", []string{"terraform-bin"}, nil, "terraform", ""},
		// A path says which file is meant.
		{"a path to the wrapper", []string{"terraform", "terraform-bin"}, nil, "first/terraform", "first/terraform"},
		{"a path to the engine", []string{"terraform", "terraform-bin"}, nil, "first/terraform-bin", "first/terraform-bin"},
		{"the engine behind by its name", []string{"terraform", "terraform-bin"}, nil, "terraform-bin", "first/terraform-bin"},
		{"not installed", []string{"tofu"}, nil, "terraform", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dirs := map[string]string{"first": t.TempDir(), "second": t.TempDir()}
			for name, files := range map[string][]string{"first": tt.first, "second": tt.second} {
				for _, file := range files {
					if dir, isDir := strings.CutSuffix(file, "/"); isDir {
						if err := os.Mkdir(filepath.Join(dirs[name], dir), 0o755); err != nil {
							t.Fatal(err)
						}
						continue
					}
					install(t, dirs[name], file)
				}
			}
			place := func(s string) string {
				for name, dir := range dirs {
					if rest, ok := strings.CutPrefix(s, name+"/"); ok {
						return filepath.Join(dir, rest)
					}
				}
				return s
			}
			// Nothing else in PATH: the machine may have an engine.
			t.Setenv("PATH", dirs["first"]+string(os.PathListSeparator)+dirs["second"])
			got, err := Find(place(tt.binary))
			switch {
			case tt.want == "" && err == nil:
				t.Errorf("Find = %s, want an error", got)
			case tt.want != "" && (err != nil || got != place(tt.want)):
				t.Errorf("Find = %s, %v, want %s", got, err, place(tt.want))
			}
		})
	}

	// Open runs what Find gives: the engine, not the wrapper before it.
	t.Run("open", func(t *testing.T) {
		dir := t.TempDir()
		install(t, dir, "terraform", "terraform-bin")
		t.Setenv("PATH", dir)
		t.Setenv(fakeEnv, "args")
		d, err := Open(context.Background(), "terraform", t.TempDir())
		if err != nil || d.String() != "opentofu 1.13.11" {
			t.Fatalf("Open by name = %v, %v, want the fake engine behind the wrapper", d, err)
		}
		// By its path, the wrapper is what was asked for.
		if _, err := Open(context.Background(), filepath.Join(dir, "terraform"), t.TempDir()); err == nil || !strings.Contains(err.Error(), "[command]terraform-bin version") {
			t.Errorf("Open by the path of the wrapper: %v, want the failure of the wrapper", err)
		}
	})
}

// A last line without a line break is a line all the same: the start of a
// creation that is reported there must reach whoever follows the apply.
func TestApplySeesALastLineWithoutALineBreak(t *testing.T) {
	d := openFake(t, "noeol")
	var seen []ApplyEvent
	if err := d.Apply(context.Background(), "plan", func(e ApplyEvent) { seen = append(seen, e) }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0].Type != "apply_start" || seen[0].Address != "x.a" {
		t.Fatalf("events: %+v", seen)
	}
}

// If the output of the engine is not read to its end, the error says so, for
// those who must know whether they saw every line. Also when the engine
// failed, which is when recover is run: os/exec reports output that was left
// behind only for a command that succeeded.
func TestOutputThatWasCutIsSaid(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs a shell")
	}
	for _, status := range []string{"0", "1"} {
		t.Setenv(fakeEnv+"_STATUS", status)
		d := openFake(t, "holds")
		var seen []string
		start := time.Now()
		err := func() error {
			_, err := d.exec(context.Background(), 300*time.Millisecond, func(line []byte) { seen = append(seen, string(line)) }, "apply")
			return err
		}()
		if !errors.Is(err, ErrOutputCut) {
			t.Errorf("the engine ended with %s: the error does not say that the output was cut: %v", status, err)
		}
		// What it printed itself was read, the late line was not waited for.
		if len(seen) != 1 || !strings.Contains(seen[0], "x.a") || time.Since(start) > 1500*time.Millisecond {
			t.Errorf("the engine ended with %s: saw %q after %s", status, seen, time.Since(start))
		}
	}
	// An engine that only fails, and whose output ends, is no such case.
	d := openFake(t, "crash")
	if _, err := d.exec(context.Background(), time.Second, func([]byte) {}, "apply"); err == nil || errors.Is(err, ErrOutputCut) {
		t.Fatalf("a failing engine: %v", err)
	}
}

// "No such object" is an answer only if all of the import's output was read.
func TestNoObjectNeedsTheWholeOutput(t *testing.T) {
	status := exec.Command(os.Args[0], "-test.run=^$")
	status.Env = append(os.Environ(), fakeEnv+"=crash")
	err := status.Run() // the stand-in ends with 1
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the stand-in ended with %v", err)
	}
	whole := &Error{Command: "tofu import", Err: exit, Output: noObjectTerraform}
	if !saysNoObject(whole) {
		t.Fatal("the answer of a provider is not taken for one")
	}
	cut := &Error{Command: "tofu import", Err: errors.Join(exit, ErrOutputCut), Output: noObjectTerraform}
	if saysNoObject(cut) {
		t.Error("an import whose output was cut was taken to say that there is no such object")
	}
}

// An engine that fails says why at its end. One that was stopped says
// nothing, whatever it had reported before, and on Unix the end of its
// process shows that a signal ended it. Whoever commits the state of an
// engine has to know the difference: the state of an engine that was stopped
// can be from before what it reported (DESIGN.md 13.7).
func TestEndedByItself(t *testing.T) {
	if !EndedByItself(nil) {
		t.Error("a command that succeeded")
	}
	apply := func(mode string) error {
		d := openFake(t, mode)
		_, err := d.exec(context.Background(), time.Second, func([]byte) {}, "apply")
		if err == nil {
			t.Fatalf("%s: no error", mode)
		}
		return err
	}
	// It printed an error of its own, and ended with a status.
	failed := apply("crash")
	var e *Error
	if !EndedByItself(failed) || Stopped(failed) != "" || !errors.As(failed, &e) || e.Signaled {
		t.Errorf("an engine that failed and said why: %v", failed)
	}
	if wrapped := fmt.Errorf("apply: %w", failed); !EndedByItself(wrapped) {
		t.Error("the same error, wrapped")
	}
	// It ended with a status, and without a word: something stopped it, or
	// the program before it.
	if silent := apply("silent"); EndedByItself(silent) || Stopped(silent) != "it failed and printed no error of its own" || !errors.As(silent, &e) || e.Signaled {
		t.Errorf("an engine that failed without an error of its own: %v (%s)", silent, Stopped(silent))
	}
	killed := apply("killed")
	if EndedByItself(killed) {
		t.Errorf("an engine whose process was killed: %v", killed)
	}
	if errors.As(killed, &e); runtime.GOOS != "windows" && (!e.Signaled || Stopped(killed) != "a signal ended its process") {
		t.Errorf("the error does not say that a signal ended the process: %v (%s)", killed, Stopped(killed))
	}
	// A signal after the engine had said why it failed: not by itself.
	if EndedByItself(&Error{Command: "tofu apply", Err: errors.New("signal: killed"), Diagnostics: e.Diagnostics, Signaled: true}) {
		t.Error("an engine that a signal ended")
	}
	// Interrupted twice, or without a place for its state: the engine says
	// why it failed, and did not finish.
	for summary, want := range map[string]string{
		"operation canceled":                 "it says that it gave up what was under way",
		"execution halted":                   "", // interrupted once
		"Operation canceled by the provider": "",
	} {
		if got := Stopped(&Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError, Summary: summary}}}); got != want {
			t.Errorf("%s: %q, want %q", summary, got, want)
		}
	}
	const secret = "s3cret"
	dumped := newError("tofu apply", errors.New("exit status 1"), []byte(`{"@message":"Emergency state dump","type":"log","state":{"version":4,"x":"`+secret+`"}}
{"type":"diagnostic","diagnostic":{"severity":"error","summary":"Failed to save state"}}
`), nil)
	if Stopped(dumped) != "it could write its state nowhere" || !dumped.StateDumped || strings.Contains(dumped.Error(), secret) {
		t.Errorf("an engine that printed its state: %s: %v", Stopped(dumped), dumped)
	}
	// A state that was cut off, on one line or on many, is not in the text.
	for _, out := range []string{
		`{"@message":"Emergency state dump","type":"log","state":{"version":4,"x":"` + secret,
		"{\n  \"version\": 4,\n  \"x\": \"" + secret + "\"\n",
		`{"version":4,"x":"` + secret + `"}`,
	} {
		text := newError("tofu apply", errors.New("exit status 1"), []byte("before\n"+out+"\n"+`{"type":"log"}`+"\nafter\n"), nil).Error()
		if strings.Contains(text, secret) || strings.Count(text, "left out") != 1 || !strings.Contains(text, "before") || !strings.Contains(text, "after") {
			t.Errorf("the output with %q: %s", out, text)
		}
	}
	cut := &Error{Command: "tofu apply", Err: errors.Join(errors.New("exit status 1"), ErrOutputCut), Diagnostics: []tfjson.Diagnostic{{Severity: tfjson.DiagnosticSeverityError}}}
	if EndedByItself(cut) || Stopped(cut) != "its output was not read to its end" {
		t.Errorf("an engine whose output was cut: %s", Stopped(cut))
	}
	if other := errors.New("exit status 1"); EndedByItself(other) || Stopped(other) != "the error is not one of a command of the engine" {
		t.Errorf("an error that is not of a command of the engine: %s", Stopped(other))
	}
}

// Only the exact words by which an engine says that a provider did not answer
// count, and each names its resource.
func TestUnanswered(t *testing.T) {
	said := func(d ...tfjson.Diagnostic) error {
		return fmt.Errorf("apply: %w", &Error{Command: "tofu apply", Err: errors.New("exit status 1"), Diagnostics: d})
	}
	for _, tt := range []struct {
		name string
		err  error
		want []string
		all  bool
	}{
		{"no error", nil, nil, false},
		{"an error that is not of an engine", errors.New("Plugin did not respond"), nil, false},
		{"the three forms, and an error of the provider", said(
			tfjson.Diagnostic{Address: "t.a", Summary: "Plugin did not respond"}, tfjson.Diagnostic{Address: "t.b", Summary: "Request cancelled"},
			tfjson.Diagnostic{Address: "t.c", Summary: "Plugin error"}, tfjson.Diagnostic{Address: "t.d", Summary: "creating the bucket: denied"}), []string{"t.a", "t.b", "t.c"}, false},
		{"one that names no resource", said(tfjson.Diagnostic{Summary: "Plugin did not respond"}), nil, true},
		{"words that only look like it", said(
			tfjson.Diagnostic{Address: "t.a", Summary: "plugin did not respond"}, tfjson.Diagnostic{Address: "t.a", Summary: "Plugin error: no"},
			tfjson.Diagnostic{Address: "t.a", Summary: "creating", Detail: "Request cancelled"}), nil, false},
	} {
		if got, all := Unanswered(tt.err); !slices.Equal(got, tt.want) || all != tt.all {
			t.Errorf("%s: %v, %t", tt.name, got, all)
		}
	}
}

// An event that is read after the engine said that it was told to stop says
// so, also if tfbraid did not tell it. If the engine says it only at its end,
// the error says so, since nothing tells before which event it was.
func TestEventsOfAnEngineThatWasToldToStop(t *testing.T) {
	for mode, want := range map[string]string{"stopped": "x.a false, x.b true, halted false", "halted": "x.a false, x.b false, halted true"} {
		d, got := openFake(t, mode), ""
		err := d.Apply(context.Background(), "plan", func(e ApplyEvent) { got += fmt.Sprintf("%s %t, ", e.Address, e.Interrupted) })
		var failed *Error
		if !errors.As(err, &failed) {
			t.Fatal(err)
		}
		if got += fmt.Sprintf("halted %t", failed.Halted); got != want {
			t.Errorf("%s: %s, want %s", mode, got, want)
		}
	}
}

// What fails after tfbraid interrupted the engine is marked, whatever the
// engine says of it: a provider may have dropped a request that it had sent.
func TestEventsAfterAnInterruptOfTfbraid(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no interrupt")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, got := openFake(t, "quiet"), ""
	err := d.Apply(ctx, "plan", func(e ApplyEvent) {
		got += fmt.Sprintf("%s %t, ", e.Address, e.Interrupted)
		cancel() // after the first
	})
	if err == nil || got != "x.a false, x.b true, " {
		t.Errorf("%s: %v", got, err)
	}
}

// EndedByItself reports whether a command that returned err ran to its end:
// nothing shows that it was stopped.
func EndedByItself(err error) bool { return Stopped(err) == "" }
