package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fakeEnv = "TFBRAID_TEST_FAKE"

// The test binary doubles as an engine whose behavior fakeEnv selects.
func TestMain(m *testing.M) {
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
		"TF_CLI_ARGS_plan=-var-file=prod.tfvars -var 'a=b' --parallelism=5", "TF_CLI_ARGS=", "TF_CLI_ARGS_apply=-target=a",
	} {
		if err := checkArgs([]string{ok}); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"TF_CLI_ARGS_plan=-target=a.b", "TF_CLI_ARGS=--target a.b", `TF_CLI_ARGS_plan="-refresh=false"`,
		"TF_CLI_ARGS_plan=-var a=b -destroy", "TF_CLI_ARGS_plan=-some-future-option",
	} {
		if err := checkArgs([]string{bad}); err == nil {
			t.Errorf("%s was accepted", bad)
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
		t.Errorf("env = %s", env)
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
