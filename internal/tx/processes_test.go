//go:build unix

package tx

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// With an engine, the tests of this package wait for its processes for most of
// their time, and one after the other they take about 25 minutes. Most of them
// cannot be t.Parallel: they name the engine's settings with t.Setenv, and
// some set a variable of the package. So the package is run as several
// processes, each with a part of the tests, one test after the other: a test
// has its environment, its working directory, and the variables of the package
// to itself, as before.

// processesVariable says how many processes run the tests. 1 runs them in the
// one that go test started. Each of the processes has it as 1.
const processesVariable = "TFBRAID_TEST_PROCESSES"

// testsAtOnce is how many tests a process is given at a time: few, so that a
// process with slow tests does not keep the others waiting at the end.
const testsAtOnce = 4

// mostProcesses is the most that run where the variable says nothing: each one
// starts engines, and a machine with many processors need not have the memory
// for as many of them.
const mostProcesses = 8

// defaultProcesses is how many run on a machine with so many processors, where
// the variable says nothing.
func defaultProcesses(processors int) int { return min(processors, mostProcesses) }

// ofOneProcess are the options of the test binary with which one process has
// to run: they list the tests, measure them, or write one file or directory.
var ofOneProcess = []string{"test.list", "test.bench", "test.fuzz", "test.cpuprofile", "test.memprofile",
	"test.blockprofile", "test.mutexprofile", "test.trace", "test.coverprofile", "test.gocoverdir", "test.outputdir"}

// processes returns how many processes run the tests. It is 1 where the tests
// are not worth it or were asked for in a way that one process has to answer,
// and where the tests share an emulator, which one test at a time can use.
func processes() (int, error) {
	n := defaultProcesses(runtime.NumCPU())
	if said := os.Getenv(processesVariable); said != "" {
		var err error
		if n, err = strconv.Atoi(said); err != nil || n < 1 {
			return 0, fmt.Errorf("%s is %q: want a number of processes, 1 or more", processesVariable, said)
		}
	}
	given := func(name string) bool { f := flag.Lookup(name); return f != nil && f.Value.String() != "" }
	if os.Getenv("TFBRAID_TEST_ENGINE") == "" || os.Getenv("TFBRAID_TEST_MOTO") != "" ||
		given("test.run") || slices.ContainsFunc(ofOneProcess, given) {
		return 1, nil
	}
	return n, nil
}

// portions cuts the names of tests into parts of at most size names. Each name is
// in one part.
func portions(names []string, size int) [][]string {
	return slices.Collect(slices.Chunk(names, size))
}

// testNames picks the names of tests out of what -test.list prints.
func testNames(listed string) []string {
	var names []string
	for _, line := range strings.Split(listed, "\n") {
		if strings.HasPrefix(line, "Test") || strings.HasPrefix(line, "Fuzz") || strings.HasPrefix(line, "Example") {
			names = append(names, strings.TrimSpace(line))
		}
	}
	return names
}

// split is a run of all tests of the package in several processes.
type split struct {
	binary string   // of the tests, which is this one
	args   []string // those of this process
	// positional is how many of args are no options. An option that stands
	// behind one of them is not read.
	positional int
	n          int
	// timeout is that of the whole run, or 0. A process is given what is left
	// of it, less margin, in which what it printed gets out: go test ends the
	// run a minute after the timeout, and what this process has not printed by
	// then is lost.
	timeout, margin time.Duration
	out             io.Writer
}

// splitOfRun is the run that go test asked this process for, in n processes.
func splitOfRun(n int) split {
	timeout, _ := flag.Lookup("test.timeout").Value.(flag.Getter).Get().(time.Duration)
	return split{binary: os.Args[0], args: os.Args[1:], positional: flag.NArg(), n: n,
		timeout: timeout, margin: min(timeout/10, time.Minute), out: os.Stdout}
}

// options are the arguments of a process: those of this one, with more options
// among them, where they are still read.
func (s split) options(more ...string) []string {
	at := len(s.args) - s.positional
	if at > 0 && s.args[at-1] == "--" {
		at--
	}
	args := slices.Concat(s.args[:at], more, s.args[at:])
	// The log of what a test reads is one file, which the processes would
	// write over each other. Without it go test keeps no result for a later
	// run, which is right: it does not know what was read.
	return slices.DeleteFunc(args, func(a string) bool { return strings.HasPrefix(a, "-test.testlogfile") })
}

// command is a process of the tests. It does not split them again, whatever
// its arguments are.
func (s split) command(ctx context.Context, more ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, s.binary, s.options(more...)...)
	cmd.Env = append(os.Environ(), processesVariable+"=1")
	// A group of its own, by which what a test left behind is ended.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// At the end of the time, for the stacks of the process. The rest
		// of its group is ended when it has ended.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return cmd.Process.Signal(syscall.SIGQUIT)
		}
		return cmd.Process.Kill()
	}
	// Also for a program that a test left behind, which holds what the process
	// wrote to.
	cmd.WaitDelay = min(s.margin/2+time.Second, 10*time.Second)
	return cmd
}

// run runs all tests of the package, and returns the code to end with. What a
// process prints is printed when it ends, as one piece. A test that hangs is
// ended by its own process, which prints "test timed out", its name, and the
// stacks. A process that does not end itself is sent SIGQUIT at the timeout. A
// process that fails is ended with all of its group. When ctx is canceled, as
// by an interrupt, all are. No part is started after that or after the time.
func (s split) run(ctx context.Context) int {
	var end time.Time
	if s.timeout > 0 {
		end = time.Now().Add(s.timeout)
	}
	listing, cancel := context.WithTimeout(ctx, time.Minute)
	listed, err := s.command(listing, "-test.list=.").Output()
	cancel()
	names := testNames(string(listed))
	if err != nil || len(names) == 0 {
		fmt.Fprintf(s.out, "FAIL: the tests could not be listed: %v\n", err)
		return 1
	}
	work := make(chan []string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	var notRun []string
	code := 0
	for range s.n {
		wg.Go(func() {
			for part := range work {
				left := time.Until(end) - s.margin
				if ctx.Err() != nil || !end.IsZero() && left <= 0 {
					mu.Lock()
					code, notRun = 1, append(notRun, part...)
					mu.Unlock()
					continue
				}
				more := []string{"-test.run=^(" + strings.Join(part, "|") + ")$"}
				of, cancel := ctx, context.CancelFunc(func() {})
				if !end.IsZero() {
					more = append(more, "-test.timeout="+left.String())
					of, cancel = context.WithDeadline(ctx, end)
				}
				cmd := s.command(of, more...)
				var said bytes.Buffer
				cmd.Stdout, cmd.Stderr = &said, &said
				err := cmd.Run()
				cancel()
				if err != nil && cmd.Process != nil {
					// What is left of the group, if anything. An engine that tfbraid
					// started is in a group of its own, and its guard ends it
					// when its owner has ended (internal/engine).
					syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				}
				mu.Lock()
				if err != nil {
					code = 1
					fmt.Fprintf(s.out, "%sFAIL: %v, in the process of %s\n", said.Bytes(), err, strings.Join(part, " "))
				} else {
					// One PASS for the run, at its end.
					s.out.Write(bytes.TrimSuffix(said.Bytes(), []byte("PASS\n")))
				}
				mu.Unlock()
			}
		})
	}
	for _, part := range portions(names, testsAtOnce) {
		work <- part
	}
	close(work)
	wg.Wait()
	if len(notRun) > 0 {
		fmt.Fprintf(s.out, "FAIL: the run was over, and these tests were not started: %s\n", strings.Join(notRun, " "))
	}
	if code == 0 {
		fmt.Fprintln(s.out, "PASS")
	} else {
		fmt.Fprintln(s.out, "FAIL")
	}
	return code
}

// exactly is the names as -test.run takes them, which the processes rely on.
var exactly = regexp.MustCompile(`^(Test|Fuzz|Example)[^()|$^]*$`)

// The processes that run the tests get every test, each once, by a name that
// -test.run takes as it is.
func TestEveryTestIsInOneProcess(t *testing.T) {
	names := testNames("TestA\nTestB\nFuzzC\nExampleD\nBenchmarkE\nok  \tpackage\t0.1s\nTestF\n")
	if want := []string{"TestA", "TestB", "FuzzC", "ExampleD", "TestF"}; !slices.Equal(names, want) {
		t.Errorf("names: %q", names)
	}
	for _, size := range []int{1, 2, 4, 5, 9} {
		var all []string
		for _, part := range portions(names, size) {
			if len(part) == 0 || len(part) > size {
				t.Errorf("a part of %d names for %d", len(part), size)
			}
			all = append(all, part...)
		}
		if !slices.Equal(all, names) {
			t.Errorf("parts of %d: %q", size, all)
		}
	}
	for _, name := range names {
		if !exactly.MatchString(name) {
			t.Errorf("%q is read as an expression", name)
		}
	}
}

// A run of all tests with an engine is split: a process that runs this test and
// was to split them has not. Each of the processes of a split run is given
// -test.run, and so is to run what it was given.
func TestAWholeRunIsSplit(t *testing.T) {
	if n, err := processes(); err != nil || n > 1 {
		t.Errorf("this process runs tests, and %d processes were to run them (%v): does TestMain still split them?", n, err)
	}
}

// standInForTests is a program in place of the binary of the tests, which lists
// five tests, two parts, and runs body for each part, with the expression of
// -test.run in $part.
func standInForTests(t *testing.T, body string) (binary, dir string) {
	t.Helper()
	dir = t.TempDir()
	binary = filepath.Join(dir, "tests")
	script := `#!/bin/sh
dir='` + dir + `'
echo "$TFBRAID_TEST_PROCESSES $*" >>"$dir/started"
for a in "$@"; do
  case $a in
    -test.list=*) printf 'TestA\nTestB\nTestC\nTestD\nTestE\n'; exit 0 ;;
    -test.run=*) part=${a#-test.run=} ;;
  esac
done
` + body + "\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary, dir
}

// runs runs the split with the stand-in, and returns its code and what it
// printed. It fails where that takes longer than within.
func runs(t *testing.T, ctx context.Context, s split, within time.Duration) (int, string) {
	t.Helper()
	var out bytes.Buffer
	s.out = &out
	start := time.Now()
	code := s.run(ctx)
	if took := time.Since(start); took > within {
		t.Errorf("it took %s:\n%s", took, out.String())
	}
	return code, out.String()
}

// A process that fails fails the run, with what it printed and the names of
// its tests, and the others run all the same. No test is run twice.
func TestAFailureInOneProcessFailsTheRun(t *testing.T) {
	binary, dir := standInForTests(t, `case $part in *TestA*) echo "--- FAIL: TestA"; echo FAIL; exit 1 ;; esac
echo PASS`)
	code, said := runs(t, context.Background(), split{binary: binary, n: 2}, 30*time.Second)
	if code != 1 || !strings.Contains(said, "--- FAIL: TestA") || !strings.Contains(said, "in the process of TestA TestB TestC TestD") || !strings.HasSuffix(said, "FAIL\n") || strings.Contains(said, "PASS") {
		t.Errorf("exit %d, printed:\n%s", code, said)
	}
	started, err := os.ReadFile(filepath.Join(dir, "started"))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"-test.run=^(TestA|TestB|TestC|TestD)$", "-test.run=^(TestE)$"} {
		if strings.Count(string(started), part) != 1 {
			t.Errorf("%s was not run once:\n%s", part, started)
		}
	}
}

// Each process, also the one that lists, is told to run what it is given
// itself. Its options stand before the arguments that are none, where they are
// read, and none of them is the log of what is read, which is one file.
func TestAProcessReadsItsOptionsAndSplitsNothing(t *testing.T) {
	for _, dashes := range [][]string{nil, {"--"}} {
		binary, dir := standInForTests(t, "echo PASS")
		args := slices.Concat([]string{"-test.v", "-test.testlogfile=/nowhere"}, dashes, []string{"first", "second"})
		code, said := runs(t, context.Background(), split{binary: binary, args: args, positional: 2, n: 2, timeout: time.Minute}, 30*time.Second)
		started, err := os.ReadFile(filepath.Join(dir, "started"))
		if code != 0 || err != nil {
			t.Fatalf("%d %v\n%s", code, err, said)
		}
		lines := strings.Split(strings.TrimSpace(string(started)), "\n")
		if len(lines) != 3 {
			t.Fatalf("%q", lines)
		}
		for _, line := range lines {
			before, _, found := strings.Cut(line, strings.TrimSpace(strings.Join(dashes, " ")+" first second"))
			if !found || !strings.HasPrefix(line, "1 -test.v ") || strings.Contains(line, "testlogfile") ||
				!strings.Contains(before, "-test.list=.") && !(strings.Contains(before, "-test.run=") && strings.Contains(before, "-test.timeout=")) {
				t.Errorf("started with %q", line)
			}
		}
	}
}

// A part that is not started because the time was over fails the run, also
// where every part that ran passed.
func TestTestsThatWereNotStartedFailTheRun(t *testing.T) {
	// The first part ends after the time for starting one, and before the end.
	binary, _ := standInForTests(t, "sleep 3; echo PASS")
	code, said := runs(t, context.Background(), split{binary: binary, n: 1, timeout: 10 * time.Second, margin: 8 * time.Second}, 30*time.Second)
	if code != 1 || !strings.Contains(said, "were not started: TestE\n") || strings.Contains(said, "in the process of") {
		t.Errorf("exit %d\n%s", code, said)
	}
}

// A process that does not end itself is sent SIGQUIT at the end of the time.
func TestAProcessThatDoesNotEndIsAskedAtTheEnd(t *testing.T) {
	binary, _ := standInForTests(t, `trap 'echo asked-to-quit; exit 2' QUIT
sleep 30 & wait`)
	code, said := runs(t, context.Background(), split{binary: binary, n: 2, timeout: 3 * time.Second}, 15*time.Second)
	if code != 1 || !strings.Contains(said, "asked-to-quit") {
		t.Errorf("exit %d\n%s", code, said)
	}
}

// startsAndLeaves is shell that starts a program that holds what the process writes to, and notes
// its ID.
const startsAndLeaves = `sleep 30 & echo $! >>"$dir/left"; `

// allEnded fails for each program of startsAndLeaves that still runs.
func allEnded(t *testing.T, dir string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "left"))
	if err != nil {
		t.Fatal(err)
	}
	for _, said := range strings.Fields(string(data)) {
		pid, err := strconv.Atoi(said)
		if err != nil {
			t.Fatal(err)
		}
		// Ended, and perhaps not waited for yet.
		runs := func() bool {
			stat, err := os.ReadFile("/proc/" + said + "/stat")
			if err != nil {
				return runtime.GOOS != "linux" && syscall.Kill(pid, 0) == nil
			}
			return !strings.Contains(string(stat), ") Z ")
		}
		for deadline := time.Now().Add(5 * time.Second); runs(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("the process %d that a test left behind still runs", pid)
				_ = syscall.Kill(pid, syscall.SIGKILL)
				break
			}
		}
	}
}

// The run does not wait for a program that a test left behind and that holds
// what the process wrote to: it fails, and the program is ended.
func TestAProgramThatATestLeftIsNotWaitedFor(t *testing.T) {
	binary, dir := standInForTests(t, startsAndLeaves+"echo PASS")
	code, said := runs(t, context.Background(), split{binary: binary, n: 2}, 15*time.Second)
	if code != 1 || !strings.Contains(said, "WaitDelay") {
		t.Errorf("exit %d\n%s", code, said)
	}
	allEnded(t, dir)
}

// An interrupt ends each process with what it started, and starts no other.
func TestAnInterruptEndsTheProcessesOfTheRun(t *testing.T) {
	binary, dir := standInForTests(t, startsAndLeaves+"wait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if data, _ := os.ReadFile(filepath.Join(dir, "left")); len(data) > 0 {
				break
			}
		}
		cancel()
	}()
	code, said := runs(t, ctx, split{binary: binary, n: 1}, 20*time.Second)
	if code != 1 || !strings.Contains(said, "were not started: TestE\n") {
		t.Errorf("exit %d\n%s", code, said)
	}
	allEnded(t, dir)
}

// hangsForTheSplit is set in the process in which TestThatHangsForTheSplit
// hangs.
const hangsForTheSplit = "TFBRAID_TEST_HANG"

func TestThatHangsForTheSplit(t *testing.T) {
	if os.Getenv(hangsForTheSplit) == "" {
		t.Skip("run by TestAHangIsSaidByItsProcess")
	}
	time.Sleep(time.Hour)
}

// A test that hangs is ended by the timeout of its own process, before that of
// the run: what that process printed, its name and the stacks, is printed by
// the run, and no part is started after it.
func TestAHangIsSaidByItsProcess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The list is made up, and a process that runs tests is the real one.
	binary := filepath.Join(t.TempDir(), "tests")
	script := "#!/bin/sh\nfor a in \"$@\"; do case $a in -test.list=*) printf 'TestThatHangsForTheSplit\\nTestB\\nTestC\\nTestD\\nTestE\\n'; exit 0 ;; esac; done\n" +
		hangsForTheSplit + "=1 exec '" + self + "' \"$@\"\n"
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	const timeout = 20 * time.Second
	code, said := runs(t, context.Background(), split{binary: binary, n: 1, timeout: timeout, margin: 2 * time.Second}, timeout)
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	for _, want := range []string{"panic: test timed out after", "TestThatHangsForTheSplit (", "goroutine ", "in the process of TestThatHangsForTheSplit TestB TestC TestD", "were not started: TestE\n"} {
		if !strings.Contains(said, want) {
			t.Errorf("%q is not in what was printed:\n%s", want, said)
		}
	}
}

// One process runs the tests where there is no engine, where some tests are
// asked for or measured, where they share an emulator, and where the variable
// says one. What is no number of processes in the variable is an error.
func TestWhenTheTestsAreRunByOneProcess(t *testing.T) {
	// The options of a run that is measured stay as go test gave them.
	set := func(name, value string) {
		f := flag.Lookup(name)
		before := f.Value.String()
		t.Cleanup(func() { f.Value.Set(before) })
		f.Value.Set(value)
	}
	want := func(n int, when string) {
		t.Helper()
		if got, err := processes(); err != nil || got != n {
			t.Errorf("%d processes %s, want %d (%v)", got, when, n, err)
		}
	}
	for _, name := range append([]string{"test.run"}, ofOneProcess...) {
		set(name, "")
	}
	t.Setenv("TFBRAID_TEST_ENGINE", "tofu")
	t.Setenv("TFBRAID_TEST_MOTO", "")
	t.Setenv(processesVariable, "3")
	want(3, "with an engine")
	t.Setenv(processesVariable, "")
	want(min(runtime.NumCPU(), 8), "where nothing is said")
	for processors, n := range map[int]int{1: 1, 4: 4, 8: 8, 64: 8} {
		if got := defaultProcesses(processors); got != n {
			t.Errorf("%d processes for %d processors, want %d", got, processors, n)
		}
	}
	t.Setenv(processesVariable, "3")
	for _, name := range []string{"test.run", "test.list", "test.bench", "test.fuzz", "test.cpuprofile", "test.memprofile",
		"test.blockprofile", "test.mutexprofile", "test.trace", "test.coverprofile", "test.gocoverdir", "test.outputdir"} {
		set(name, "x")
		want(1, "with -"+name)
		set(name, "")
	}
	t.Setenv("TFBRAID_TEST_MOTO", "http://127.0.0.1:5000")
	want(1, "that share an emulator")
	t.Setenv("TFBRAID_TEST_MOTO", "")
	os.Unsetenv("TFBRAID_TEST_ENGINE")
	want(1, "without an engine")
	for _, said := range []string{"0", "-2", "many", "1.5"} {
		t.Setenv(processesVariable, said)
		if n, err := processes(); err == nil || !strings.Contains(err.Error(), processesVariable) {
			t.Errorf("%q: %d processes, %v", said, n, err)
		}
	}
}
