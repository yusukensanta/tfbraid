package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// providerBlock is the provider of every case. The version is fixed: the
// rules are written for it (docs/policy-aws.md).
const providerBlock = `terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "6.75.0"
    }
  }
}
provider "aws" {
  region                      = "us-east-1"
  max_retries                 = 2
  s3_use_path_style           = true
  skip_credentials_validation = true
  skip_metadata_api_check     = true
  skip_requesting_account_id  = true
}
# The steps of a case differ in this value, so that a resource which has it in
# an attribute is updated.
variable "v" { type = string }
# What a case needs and no file should hold (material.go).
variable "certificate" { type = string }
variable "private_key" { type = string }
variable "password" { type = string }
variable "public_key" { type = string }
variable "zip" { type = string }
`

// workspace is the directory in which one case runs.
type workspace struct {
	engine, dir string
	tofu        bool
	files       map[string]string // of the case, by name
	recorder    *recorder
	made        material
	state       []object
	steps       int
	known       associations
}

func openWorkspace(ctx context.Context, engine, dir string, files map[string]string, r *recorder, made material) (*workspace, error) {
	w := &workspace{engine: engine, dir: dir, files: files, recorder: r, made: made, known: associations{}}
	version, err := w.run(ctx, nil, "version")
	if err != nil {
		return nil, err
	}
	w.tofu = bytes.HasPrefix(version, []byte("OpenTofu"))
	if err := os.WriteFile(filepath.Join(dir, "provider.tf"), []byte(providerBlock), 0o600); err != nil {
		return nil, err
	}
	// init alone may leave the machine: it fetches the provider, and talks to
	// no cloud.
	cmd := exec.CommandContext(ctx, engine, "init", "-input=false", "-no-color")
	cmd.Dir = dir
	cmd.Env = withoutSettings(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("init: %w\n%s", err, out)
	}
	return w, nil
}

// withoutSettings drops what the caller has set for AWS and for the engine,
// but for its command line configuration, which says where providers are.
func withoutSettings(caller []string) []string {
	return slices.DeleteFunc(slices.Clone(caller), func(entry string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(entry), "=")
		for _, prefix := range []string{"AWS_", "TF_LOG", "TF_VAR_", "TF_CLI_ARGS"} {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return name == "TF_WORKSPACE" || name == "TF_DATA_DIR"
	})
}

// environment is what the engine and the provider see. Nothing of the caller's
// AWS settings is passed on, so that no profile, no endpoint of one service,
// and no real credentials can lead a call anywhere but to the recorder. What is
// not for loopback goes to the recorder too, as the proxy, which refuses it.
func environment(caller []string, recorder string, made material) []string {
	env := slices.DeleteFunc(withoutSettings(caller), func(entry string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(entry), "=")
		return strings.HasSuffix(name, "_PROXY") // init needs it, and nothing else
	})
	return append(env,
		"AWS_ENDPOINT_URL="+recorder, "AWS_REGION=us-east-1",
		"AWS_ACCESS_KEY_ID=test", "AWS_SECRET_ACCESS_KEY=test",
		"AWS_CONFIG_FILE="+os.DevNull, "AWS_SHARED_CREDENTIALS_FILE="+os.DevNull, "AWS_EC2_METADATA_DISABLED=true",
		"HTTP_PROXY="+recorder, "HTTPS_PROXY="+recorder, "NO_PROXY=127.0.0.1",
		"TF_VAR_certificate="+made.certificate, "TF_VAR_private_key="+made.privateKey, "TF_VAR_public_key="+made.publicKey, "TF_VAR_zip="+made.zip,
		"TF_VAR_password="+made.password,
		"CHECKPOINT_DISABLE=1", "TF_IN_AUTOMATION=1", "TF_INPUT=0")
}

func (w *workspace) run(ctx context.Context, extra []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, w.engine, args...)
	cmd.Dir = w.dir
	// An interrupt lets the engine end the provider, which would outlive a kill.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	cmd.Env = append(environment(os.Environ(), w.recorder.URL, w.made), extra...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s: %w\n%s", args[0], err, stderr.Bytes())
	}
	return out, nil
}

// step is one configuration of a case: some of its files, and the value that
// makes updates.
type step struct {
	Name  string
	Files []string
	V     string
	// Attempt marks a step that is known to fail: what it did on the way
	// counts, and its error is kept.
	Attempt bool
}

// Some attempts do not fail, but wait for something that the emulator never
// answers. So a command of an attempt may take attemptTime from the first
// request that the provider sends in it. It does not count from its start: on a
// busy machine the engine and the provider can take longer than that to get
// there, and an attempt that is ended before its write shows nothing. startTime
// is the limit for one that sends nothing at all.
const (
	attemptTime = 90 * time.Second
	startTime   = 10 * time.Minute
)

var errCut = errors.New("ended, because it only waited")

// limited returns a context that ends when an attempt has had its time.
func limited(ctx context.Context, first <-chan struct{}, start, attempt time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		select {
		case <-ctx.Done():
			return
		case <-time.After(start):
			return
		case <-first:
		}
		select {
		case <-ctx.Done():
		case <-time.After(attempt):
		}
	}()
	return ctx, cancel
}

// attempt is run for a command of an attempt.
func (w *workspace) attempt(ctx context.Context, extra []string, args ...string) ([]byte, error) {
	short, cancel := limited(ctx, w.recorder.next(), startTime, attemptTime)
	defer cancel()
	out, err := w.run(short, extra, args...)
	if err != nil && short.Err() != nil && ctx.Err() == nil {
		err = fmt.Errorf("%w: %w", errCut, err)
	}
	return out, err
}

// apply plans and applies one step and returns what happened.
func (w *workspace) apply(ctx context.Context, s step) (applied, error) {
	out := applied{Name: s.Name, Before: w.state, Attempt: s.Attempt}
	w.steps++
	if err := w.write(s.Files); err != nil {
		return out, err
	}
	log := filepath.Join(w.dir, fmt.Sprintf("log-%d", w.steps))
	if err := w.change(ctx, s, log, &out); err != nil {
		if !s.Attempt || ctx.Err() != nil {
			return out, err
		}
		out.Failed = err
	}

	after, err := readState(filepath.Join(w.dir, "terraform.tfstate"))
	if err != nil {
		return out, err
	}
	out.After, w.state = after, after
	// The calls of the plan are among these. Terraform sends no write while
	// it plans (DESIGN.md 3.3); if a provider did, it would be found here.
	requests, refused := w.recorder.take()
	if len(refused) > 0 {
		out.Failed = fmt.Errorf("requests that would have left the machine were refused: %s", strings.Join(refused, ", "))
		if !s.Attempt {
			return out, out.Failed
		}
	}
	for _, r := range requests {
		w.known.learn(r.Answer)
	}
	out.Associations = maps.Clone(w.known)
	// A call that was refused is in the log, and so is one that an interrupt
	// ended before it arrived.
	whole := len(refused) == 0 && !errors.Is(out.Failed, errCut)
	out.Calls, err = calls(requests, log, whole)
	return out, err
}

// write puts the named files of the case into the directory, and no other.
func (w *workspace) write(files []string) error {
	for name, text := range w.files {
		path := filepath.Join(w.dir, name)
		if !slices.Contains(files, name) {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// change makes the plan of a step, keeps what tfbraid needs of it, and
// applies it. The plan is without refresh: every step starts from the state
// that the one before has just written.
func (w *workspace) change(ctx context.Context, s step, log string, out *applied) error {
	logged := []string{"TF_LOG_PROVIDER=DEBUG", "TF_LOG_PATH=" + log}
	run := w.run
	if s.Attempt {
		run = w.attempt
	}
	if _, err := run(ctx, logged, "plan", "-input=false", "-no-color", "-refresh=false", "-lock=false", "-var", "v="+s.V, "-out=tfplan"); err != nil {
		return err
	}
	shown, err := w.run(ctx, nil, "show", "-json", "tfplan")
	if err != nil {
		return err
	}
	var plan tfjson.Plan
	if err := json.Unmarshal(shown, &plan); err != nil {
		return err
	}
	config, err := discover.Load(w.dir, ".", w.tofu)
	if err != nil {
		return err
	}
	out.Input = discover.Input{Head: &plan, Final: &plan, BaseConfig: config, HeadConfig: config}
	_, err = run(ctx, logged, "apply", "-input=false", "-no-color", "-lock=false", "tfplan")
	return err
}

// readState returns the resource instances of a state file. The engine could
// print them, and would start the provider for it, which is most of the time
// that a step takes.
func readState(path string) ([]object, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // nothing was ever applied
	}
	if err != nil {
		return nil, err
	}
	var state struct {
		Version   int
		Resources []struct {
			Mode, Type, Name string
			Instances        []struct{ Attributes map[string]any }
		}
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if err := d.Decode(&state); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if state.Version != 4 {
		return nil, fmt.Errorf("%s has version %d of the format, and 4 is known", path, state.Version)
	}
	var out []object
	for _, r := range state.Resources {
		for _, i := range r.Instances {
			if r.Mode == "managed" {
				out = append(out, object{Address: r.Type + "." + r.Name, Type: r.Type, Values: i.Attributes})
			}
		}
	}
	return out, nil
}
