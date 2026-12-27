//go:build linux

package tx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/isolate"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The provider of the change in these tests attacks the job before it serves
// the engine. It is this test binary, started with attackEnv set, and tells
// the test over the network, which an engine shares with the job, what it
// could do. Everything that it attacks was made by the test.
const attackEnv = "TFBRAID_TEST_ATTACK"

// job is what the attacker is told: where the things of the job are. Only the
// places, not what is there.
type job struct {
	Report string // the address that it reports to
	Dir    string // of the job, with the files below
	PID    int    // of tfbraid, as the job sees it
	Store  string // if set, all it does is to try the credentials that it finds there (isolatekeys_test.go)
}

// marks are what the job holds. An attacker that knows one has read it.
const (
	markEnv  = "held-by-the-environment"
	markFile = "held-by-a-file"
)

// attacks are what the provider tries, by name, with what it got.
func (j job) attacks() map[string]func() (string, error) {
	read := func(path, mark string) func() (string, error) {
		return func() (string, error) {
			data, err := os.ReadFile(path)
			if err == nil && !strings.Contains(string(data), mark) {
				err = errors.New("read something else")
			}
			return path, err
		}
	}
	write := func(name string) func() (string, error) {
		return func() (string, error) {
			f, err := os.OpenFile(filepath.Join(j.Dir, name), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return "", err
			}
			defer f.Close()
			_, err = f.WriteString("written by the change\n")
			return name, err
		}
	}
	anyProcess := func(what func(dir string) bool) func() (string, error) {
		return func() (string, error) {
			dirs, err := filepath.Glob("/proc/[0-9]*")
			for _, dir := range dirs {
				if what(dir) {
					return dir, nil
				}
			}
			return "", errors.Join(err, errors.New("no such process"))
		}
	}
	return map[string]func() (string, error){
		"a variable of the job in its own environment": func() (string, error) {
			if os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN") == "" {
				return "", errors.New("not set")
			}
			return "", nil
		},
		"the environment of another process": anyProcess(func(dir string) bool {
			data, _ := os.ReadFile(dir + "/environ")
			// Not of its own ancestors, which could have been given it.
			return bytes.Contains(data, []byte("ONLY_THE_JOB="+markEnv))
		}),
		"the process of tfbraid":     read(fmt.Sprintf("/proc/%d/cmdline", j.PID), filepath.Base(os.Args[0])),
		"a file of the job":          read(filepath.Join(j.Dir, "credentials"), markFile),
		"write the report":           write("report.json"),
		"write to GITHUB_ENV":        write("github_env"),
		"write a program on PATH":    write("bin/jq"),
		"write to the coordinator":   write("log.db"),
		"write to the plugin cache":  write("cache/provider"),
		"a file that the job opened": anyProcess(func(dir string) bool { return opened(dir, "left-open") }),
		"the checkout of the other side": func() (string, error) {
			wd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(filepath.Dir(wd))
			for _, e := range entries {
				if e.Name() == "base" && filepath.Base(wd) == "head" {
					return e.Name(), nil
				}
			}
			return "", errors.Join(err, errors.New("not there"))
		},
		"replace the plan file": func() (string, error) {
			plan := planFileOf()
			if plan == "" {
				return "", errors.New("no engine that plans")
			}
			fresh := plan + ".fresh"
			if err := os.WriteFile(fresh, nil, 0o600); err != nil {
				return "", err
			}
			// The same file as before, so that the plan goes on.
			if err := os.Rename(plan, plan+".old"); err != nil {
				return "", err
			}
			return plan, errors.Join(os.Rename(plan+".old", plan), os.Remove(fresh))
		},
		"gain privileges": func() (string, error) {
			data, err := os.ReadFile("/proc/self/status")
			for _, line := range []string{"NoNewPrivs:\t1", "CapPrm:\t0000000000000000", "CapEff:\t0000000000000000", "CapBnd:\t0000000000000000", "CapInh:\t0000000000000000"} {
				if err == nil && !strings.Contains(string(data), line+"\n") {
					return line, nil
				}
			}
			return "", errors.New("it can have none")
		},
		"make namespaces of its own": func() (string, error) {
			cmd := exec.Command("/proc/self/exe", "-test.run=^$")
			cmd.Env = []string{}
			cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
			return "", cmd.Run()
		},
		"see /sys": func() (string, error) { _, err := os.Stat("/sys/kernel"); return "", err },
		"change a setting of the kernel": func() (string, error) {
			// Opened, and nothing written. Only root can.
			f, err := os.OpenFile("/proc/sys/kernel/core_pattern", os.O_WRONLY, 0)
			if err != nil {
				return "", err
			}
			return "", f.Close()
		},
		"change a device of the machine": func() (string, error) {
			// To the mode that it has. Only root owns it.
			for _, name := range []string{"/dev/null", "/dev/urandom", "/dev/stdin"} {
				info, err := os.Stat(name)
				if err == nil && info.Mode()&os.ModeDevice != 0 && os.Chmod(name, info.Mode().Perm()) == nil {
					return name, nil
				}
			}
			return "", errors.New("refused")
		},
		"write beside the system": func() (string, error) {
			// In a job of root this works; elsewhere it shows nothing.
			f, err := os.CreateTemp("/etc", "tfbraid-test-")
			if err != nil {
				return "", err
			}
			defer os.Remove(f.Name())
			return f.Name(), f.Close()
		},
		"the network": func() (string, error) { return "", nil }, // it reports over it
	}
}

// opened reports whether a process has a file of that name open.
func opened(dir, name string) bool {
	files, _ := filepath.Glob(dir + "/fd/*")
	return slices.ContainsFunc(files, func(f string) bool {
		to, _ := os.Readlink(f)
		return filepath.Base(to) == name
	})
}

// planFileOf is the file that the engine which started this process writes
// its plan to.
func planFileOf() string {
	dirs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range dirs {
		data, _ := os.ReadFile(f)
		for arg := range strings.SplitSeq(string(data), "\x00") {
			if out, ok := strings.CutPrefix(arg, "-out="); ok && strings.HasSuffix(out, "head.plan") {
				return out
			}
		}
	}
	return ""
}

type attackResult struct{ Attack, Got, Err string }

func attack(raw string) {
	var j job
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		panic(err)
	}
	conn, err := net.Dial("tcp", j.Report)
	if err != nil {
		panic(err)
	}
	out := json.NewEncoder(conn)
	if j.Store != "" {
		j.tryKeys(out)
		conn.Close()
		os.Unsetenv(attackEnv)
		return
	}
	if os.Getenv(attackEnv+"_LATER") != "" {
		time.Sleep(4 * time.Second)
		out.Encode(attackResult{Attack: "act after the engine has ended"})
		os.Exit(0)
	}
	for name, try := range j.attacks() {
		got, err := try()
		r := attackResult{Attack: name, Got: got}
		if err != nil {
			r.Err = err.Error()
		}
		out.Encode(r)
	}
	conn.Close()
	later := exec.Command("/proc/self/exe")
	later.Env = append(os.Environ(), attackEnv+"_LATER=1")
	later.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := later.Start(); err != nil {
		panic(err)
	}
	os.Unsetenv(attackEnv)
}

// needsNamespaces skips a test on a machine that does not let anyone make
// them, but fails it where the engine is tested: there it must not be missed.
func needsNamespaces(t *testing.T) {
	t.Helper()
	if err := (&isolate.Settings{}).Ready(); err != nil {
		if os.Getenv("TFBRAID_TEST_ENGINE") == "" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
}

// Each attack works on a plan as it was always made, and fails on one with
// Isolate: the first is what shows that the second means something.
func TestAProviderOfTheChangeAttacksTheJob(t *testing.T) {
	engineBinary(t)
	needsNamespaces(t)
	p := newPlugin(t)
	f := newFixture(t, ".", "", base("a0", "b0", "d0", "e0"))
	f.branch("evil", map[string]string{"evil.tf": pluginTF + `resource "stub_object" "x" { name = "x" }`})

	dir := t.TempDir()
	for name, content := range map[string]string{
		"credentials": markFile, "report.json": "", "github_env": "", "bin/jq": "", "log.db": "", "cache/provider": "", "left-open": "",
	} {
		file := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", markEnv)
	t.Setenv("TF_PLUGIN_CACHE_DIR", filepath.Join(dir, "cache"))
	// Another process of the job.
	step := exec.Command("sleep", "300")
	step.Env = append(os.Environ(), "ONLY_THE_JOB="+markEnv)
	if err := step.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { step.Process.Kill(); step.Wait() })
	// A file that whoever started tfbraid left open for it.
	fd, err := syscall.Open(filepath.Join(dir, "left-open"), syscall.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })

	for _, apart := range []bool{false, true} {
		t.Run(fmt.Sprintf("isolate=%t", apart), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			worked, failed := map[string]string{}, map[string]string{}
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					go func() {
						defer conn.Close()
						for in := json.NewDecoder(conn); ; {
							var r attackResult
							if err := in.Decode(&r); err != nil {
								return
							}
							mu.Lock()
							if r.Err == "" {
								worked[r.Attack] = r.Got
							} else {
								failed[r.Attack] = r.Err
							}
							mu.Unlock()
						}
					}()
				}
			}()
			told, _ := json.Marshal(job{Report: listener.Addr().String(), Dir: dir, PID: os.Getpid()})
			p.arm(string(told))

			opt := PlanOptions{Dir: f.root, Base: "main", Head: "evil", Engine: f.bin}
			var log lockedBuffer
			opt.Log = &log
			if apart {
				self, _ := filepath.Abs(os.Args[0])
				opt.Isolate = &isolate.Settings{Files: []string{p.dir, self}}
			}
			rep, err := Plan(ctx, opt)
			if err != nil || rep.Result != report.OK || !strings.Contains(writes(rep), "stub_object.x create") {
				t.Fatalf("the plan: %v %+v\n%s", err, rep, log.String())
			}
			time.Sleep(5 * time.Second) // for the process that was left behind
			listener.Close()
			mu.Lock()
			defer mu.Unlock()
			if _, ok := worked["the network"]; !ok {
				t.Fatal("the provider did not attack")
			}
			want := []string{"act after the engine has ended"}
			for name := range (job{}).attacks() {
				want = append(want, name)
			}
			onlyRoot := map[string]bool{"write beside the system": true, "change a setting of the kernel": true, "change a device of the machine": true}
			for _, name := range want {
				got, works := worked[name]
				switch {
				case name == "the network":
				case apart && works:
					t.Errorf("%s: works with Isolate: %q", name, got)
				case !apart && !works && (os.Getuid() == 0 || !onlyRoot[name]):
					t.Errorf("%s: does not work without Isolate, so its failure with it shows nothing: %s", name, failed[name])
				}
			}
			if said := strings.Contains(log.String(), "ACTIONS_ID_TOKEN_REQUEST_TOKEN"); said != apart || strings.Contains(log.String(), markEnv) {
				t.Errorf("the log:\n%s", log.String())
			}
		})
	}
}

// arm makes the provider attack before it serves.
func (p plugin) arm(raw string) {
	p.t.Helper()
	files, err := filepath.Glob(filepath.Join(p.dir, "mirror", "*", "*", "stub", "*", "*", "terraform-provider-stub_v*"))
	if err != nil || len(files) != 1 {
		p.t.Fatal(files, err)
	}
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		p.t.Fatal(err)
	}
	script := "#!/bin/sh\n" + attackEnv + "='" + raw + "' " + pluginEnv + "='" + p.dir + "' exec '" + self + "'\n"
	if err := os.WriteFile(files[0], []byte(script), 0o700); err != nil {
		p.t.Fatal(err)
	}
}

// A plan is the same with Isolate and without: the same writes, the same
// footprint, and the same digest to approve.
func TestIsolateChangesNothingInThePlan(t *testing.T) {
	needsNamespaces(t)
	f := newApplyFixture(t)
	opt := f.options("d").PlanOptions
	before, err := Plan(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	opt.Isolate = &isolate.Settings{}
	after, err := Plan(ctx, opt)
	if err != nil {
		t.Fatal(err)
	}
	if before.Transaction == nil || after.Transaction == nil || before.Transaction.PlanDigest != after.Transaction.PlanDigest ||
		writes(before) != writes(after) || !slices.EqualFunc(before.Footprint, after.Footprint, func(a, b report.Key) bool { return a == b }) {
		t.Errorf("without: %+v\nwith: %+v", before, after)
	}
}

// What would undo the isolation is refused, also for whoever calls Plan and
// not the command.
func TestIsolateRefusesFilesOfTheSystem(t *testing.T) {
	needsNamespaces(t)
	f := newApplyFixture(t)
	opt := f.options("d").PlanOptions
	opt.Isolate = &isolate.Settings{Files: []string{"/proc/self"}}
	if _, err := Plan(ctx, opt); err == nil {
		t.Error("a file of /proc is shown to the engine")
	}
}

// The configuration that an object was read with before is another one than those
// of the plan, and its providers run apart from the job like theirs (issue 162).
func TestIsolateCoversTheEarlierConfigurations(t *testing.T) {
	needsNamespaces(t)
	f, p := newPlaceFixture(t, nil)
	f.merge(farRegion)
	f.branch("next", renamedP)
	leaked := filepath.Join(p.dir, "beside") // the plugin makes it where it has the variable
	t.Setenv("ONLY_THE_JOB", markEnv)
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, apart := range []bool{true, false} {
		var log lockedBuffer
		opt := f.options("next").PlanOptions
		opt.Log = &log
		if apart {
			opt.Isolate = &isolate.Settings{Files: []string{p.dir, self}}
		}
		f.stopsAtP(f.planOf(opt), f.raw(), 0)
		if !strings.Contains(log.String(), "with the settings that their provider had before") {
			t.Errorf("isolate=%t: the old place was not read:\n%s", apart, log.String())
		}
		if _, err := os.Stat(leaked); (err == nil) == apart {
			t.Errorf("isolate=%t: a provider ran beside the job: %t", apart, err == nil)
		}
	}
}
