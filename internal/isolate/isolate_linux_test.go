package isolate

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// changeEnv makes this program try to change, as their owner, the files that
// an engine is given: it prints what it could change. Each gets the mode that
// it has, so that nothing is different if it works.
const changeEnv = "TF_VAR_TFBRAID_TEST_CHANGE"

func changeFiles() {
	try := func(name string, fd int) {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) != nil {
			return
		}
		mode := st.Mode & 0o7777
		if syscall.Fchmod(fd, mode) == nil {
			fmt.Println("fchmod", name)
		}
		if syscall.Chmod("/proc/self/fd/"+strconv.Itoa(fd), mode) == nil {
			fmt.Println("chmod", name)
		}
	}
	try("stdin", 0)
	for _, name := range []string{"/dev/stdin", "/proc/self/exe", "/proc/self/cwd", "/proc/self/root"} {
		if info, err := os.Stat(name); err == nil && syscall.Chmod(name, uint32(info.Mode().Perm())) == nil {
			fmt.Println("chmod", name)
		}
	}
	// Whether a file can be changed is decided by its mount: one file of
	// each is enough.
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		panic(err)
	}
	for line := range strings.Lines(string(mounts)) {
		at := strings.Fields(line)[4]
		if fd, err := syscall.Open(at, syscall.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			try(at, fd)
			syscall.Close(fd)
		}
	}
	// What the two outputs are, for the test to compare.
	for _, fd := range []string{"1", "2"} {
		to, _ := os.Readlink("/proc/self/fd/" + fd)
		fmt.Println("output", strings.TrimRight(to, "0123456789[]"))
	}
	os.Exit(0)
}

const probeEnv = "TF_VAR_TFBRAID_TEST_PROBE" // a variable that an engine gets

func TestMain(m *testing.M) {
	Inside()
	if os.Getenv(changeEnv) != "" {
		changeFiles()
	}
	if os.Getenv(probeEnv) != "" {
		// Where this runs, nobody can make further namespaces.
		if err := (&Settings{}).Ready(); errors.Is(err, ErrNamespaces) && !errors.Is(err, ErrSystem) {
			os.Exit(0)
		} else {
			println("ready:", err == nil)
		}
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func ready(t *testing.T) *Settings {
	t.Helper()
	s := &Settings{Mount: t.TempDir()}
	if err := s.Ready(); err != nil {
		if os.Getenv("TFBRAID_TEST_ENGINE") == "" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	return s
}

// run runs a script of the shell isolated, in a directory that it may write
// to, and returns what it printed.
func run(t *testing.T, s *Settings, phase Phase, script string, binds ...Bind) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir, cmd.Env = t.TempDir(), os.Environ()
	started, err := s.Command(cmd, phase, append(binds, Bind{Path: cmd.Dir, Write: true}))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := started(cmd.Start()); err != nil {
		cmd.Wait()
		return out.String(), err
	}
	err = cmd.Wait() // first: the output is read until then
	return out.String(), err
}

func TestWhatAnEngineSees(t *testing.T) {
	s := ready(t)
	job := t.TempDir()
	for _, name := range []string{"seen", "unseen"} {
		if err := os.WriteFile(filepath.Join(job, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(job, "home")
	if err := errors.Join(os.Mkdir(home, 0o700), os.WriteFile(filepath.Join(home, ".netrc"), []byte("x"), 0o600), os.WriteFile(filepath.Join(home, ".terraformrc"), []byte("rc"), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	s.Files = []string{filepath.Join(job, "seen")}
	for name, tt := range map[string]struct {
		phase  Phase
		script string
		want   string
	}{
		"it is alone":                  {Run, `echo $$; ls /proc | grep -c '^[0-9]*$' | tr 0-9 n`, "1\nn"},
		"a file that was named":        {Run, "cat " + job + "/seen", "seen"},
		"and it cannot be written":     {Run, "(echo x >>" + job + "/seen) 2>/dev/null || echo no", "no"},
		"nothing else beside it":       {Run, "ls " + job, "home\nseen"},
		"an empty home":                {Run, "ls -A ~; echo x >~/f && cat ~/f", "x"},
		"the configuration, for init":  {Init, "cat ~/.terraformrc; cat ~/.netrc 2>/dev/null || echo no", "rcno"},
		"its directory can be written": {Run, "echo x >f && cat f", "x"},
		"the root cannot":              {Run, "for d in / /usr /etc /dev; do (echo x >$d/tfbraid-test) 2>/dev/null && echo $d; done; echo end", "end"},
		// Opened, and nothing written: for root these are those of the machine.
		"nor settings of the kernel": {Run, "for f in kernel/core_pattern kernel/hostname vm/overcommit_memory; do (: >>/proc/sys/$f) 2>/dev/null && echo $f; done; (: >>/proc/sysrq-trigger) 2>/dev/null && echo sysrq; echo end", "end"},
		"a small root":               {Run, "for d in /sys /run /var /root/.ssh /boot /etc/shadow /etc/sudoers /.old; do [ -e $d ] && echo $d; done; echo end", "end"},
		"a small /dev":               {Run, "ls /dev; echo x >/dev/null; head -c1 /dev/urandom | wc -c", "fd\nfull\nnull\nrandom\nstderr\nstdin\nstdout\nurandom\nzero\n1"},
		// No pipe in the line: the shell holds its end of one until the second
		// program has started, and ls can be there first and see a fourth file.
		// And not ls alone: a shell may become its only command, which then
		// lists the directory that it has open itself.
		"nothing open but three files": {Run, "ls /proc/$$/fd; :", "0\n1\n2"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run(t, s, tt.phase, tt.script)
			if err != nil || strings.TrimSpace(out) != tt.want {
				t.Errorf("%q, %v; want %q", out, err, tt.want)
			}
		})
	}
}

func TestThePluginCacheIsWrittenByInitAlone(t *testing.T) {
	s, cache := ready(t), t.TempDir()
	t.Setenv("TF_PLUGIN_CACHE_DIR", cache)
	const script = `(echo x >"$TF_PLUGIN_CACHE_DIR/f") 2>/dev/null && echo written || echo no`
	for phase, want := range map[Phase]string{Init: "written\n", Run: "no\n"} {
		if out, err := run(t, s, phase, script); err != nil || out != want {
			t.Errorf("phase %d: %q, %v", phase, out, err)
		}
	}
}

// The owner of a file can change it without any capability. So of all that an
// engine is given, only what is its own may be changed, whoever runs it. As
// root this is about the devices of the machine.
func TestWhatAnEngineCanChange(t *testing.T) {
	s := ready(t)
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	s.Files = []string{self}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(changeEnv, "1")
	cmd := exec.Command(self)
	cmd.Dir, cmd.Env = t.TempDir(), os.Environ()
	started, err := s.Command(cmd, Run, []Bind{{Path: cmd.Dir, Write: true}})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := started(cmd.Start()); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	own := map[string]bool{"output pipe:": true, "chmod /proc/self/cwd": true}
	for _, at := range []string{cmd.Dir, home, "/tmp"} {
		own["chmod "+at], own["fchmod "+at] = true, true
	}
	got := strings.Split(strings.TrimSpace(out.String()), "\n")
	for _, line := range got {
		if !own[line] {
			t.Errorf("an engine can: %s", line)
		}
	}
	if !slices.Contains(got, "fchmod "+cmd.Dir) {
		t.Errorf("it cannot change its own directory, so this shows nothing: %q", got)
	}
}

// An output that is a file of the job is refused: an engine that owns the file
// could change it through the descriptor.
func TestTheOutputIsAPipe(t *testing.T) {
	s := ready(t)
	file, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for _, both := range []bool{false, true} {
		cmd := exec.Command("/bin/sh", "-c", "echo ran")
		cmd.Dir = t.TempDir()
		cmd.Stderr = file
		if both {
			cmd.Stdout = file
		}
		started, err := s.Command(cmd, Run, []Bind{{Path: cmd.Dir, Write: true}})
		if err != nil {
			t.Fatal(err)
		}
		if err := started(cmd.Start()); err == nil || !strings.Contains(err.Error(), "not a pipe") {
			t.Errorf("a file as output: %v", err)
		}
		cmd.Wait()
	}
	if info, err := file.Stat(); err != nil || info.Size() != 0 {
		t.Errorf("the engine ran: %v, %v", info, err)
	}
}

// How an engine ends is how the process ends.
func TestTheEndOfAnEngine(t *testing.T) {
	s := ready(t)
	_, err := run(t, s, Run, "exit 7")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Errorf("the end: %v", err)
	}
	// What cannot run there is said, and is not taken for a lack of namespaces.
	dir := t.TempDir()
	script := filepath.Join(dir, "engine")
	if err := os.WriteFile(script, []byte("#!"+dir+"/interpreter\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(script)
	cmd.Dir = dir
	started, err := s.Command(cmd, Run, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := started(cmd.Start()); err == nil || errors.Is(err, ErrNamespaces) || !strings.Contains(err.Error(), "the engine does not start") {
		t.Errorf("an engine without its interpreter: %v", err)
	}
	cmd.Wait()
}

// What is named may lie behind a link, and is seen by the name that it was
// given. A link in what is shown leads nowhere outside, also while the root
// directory is made: nothing of the job is mounted over or written to.
func TestNamedThroughALink(t *testing.T) {
	s, dir := ready(t), t.TempDir()
	if err := errors.Join(os.MkdirAll(dir+"/real/in", 0o700), os.WriteFile(dir+"/real/in/f", []byte("content"), 0o600), os.Symlink(dir+"/real", dir+"/link")); err != nil {
		t.Fatal(err)
	}
	s.Files = []string{dir + "/link/in"}
	if out, err := run(t, s, Run, "cat "+dir+"/link/in/f; [ -e "+dir+"/real ] || echo ' alone'", Bind{Path: dir + "/link/in/f"}); err != nil || out != "content alone\n" {
		t.Errorf("%q, %v", out, err)
	}
	if to, err := os.Readlink(dir + "/link"); err != nil || to != dir+"/real" {
		t.Errorf("the link of the job: %q, %v", to, err)
	}
	s.Files = []string{dir + "/missing"}
	if _, err := run(t, s, Run, ":"); err == nil || errors.Is(err, ErrNamespaces) {
		t.Errorf("a file that is not there: %v", err)
	}
}

// Where no namespaces can be made, the error is ErrNamespaces. An isolated
// engine is such a place.
func TestWithoutNamespaces(t *testing.T) {
	s := ready(t)
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	s.Files = []string{self}
	t.Setenv(probeEnv, "1")
	if out, err := run(t, s, Run, "exec "+self); err != nil {
		t.Errorf("%v: %s", err, out)
	}
}

// Someone who starts this program by the name of the process that becomes an
// engine gets nothing: without a PID namespace it is this program as always,
// and in one it finds nobody who tells it what to run.
func TestInsideNeedsWhoeverMadeIt(t *testing.T) {
	ready(t)
	cmd := exec.Command("/proc/self/exe")
	cmd.Args = []string{insideName}
	cmd.Env = []string{probeEnv + "=1"} // so that it does not run the tests
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "ready: true") {
		t.Errorf("outside: %v: %s", err, out)
	}
	cmd = exec.Command("/proc/self/exe")
	cmd.Args = []string{insideName}
	cmd.Env = []string{probeEnv + "=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
	}
	out, err = cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 125 {
		t.Errorf("as the first process: %v: %s", err, out)
	}
}
