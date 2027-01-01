//go:build unix

package tx

import (
	"bytes"
	"context"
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
// one that go test started.
const processesVariable = "TFBRAID_TEST_PROCESSES"

// testsAtOnce is how many tests a process is given at a time: few, so that a
// process with slow tests does not keep the others waiting at the end.
const testsAtOnce = 4

// processes returns how many processes run the tests. It is 1 where the tests
// are not worth it or were asked for in a way that one process has to answer.
func processes() int {
	if os.Getenv("TFBRAID_TEST_ENGINE") == "" {
		return 1
	}
	if f := flag.Lookup("test.run"); f.Value.String() != "" || ofMeasuring() {
		return 1
	}
	if n, err := strconv.Atoi(os.Getenv(processesVariable)); err == nil && n > 0 {
		return n
	}
	return runtime.NumCPU()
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

// inProcesses runs all tests of the package in n processes, and returns the
// code to end with. Each process is binary, which is this one, with the options
// of go test and the names of its tests. What a process prints is printed when it ends, as one
// piece.
func inProcesses(binary string, n int, out io.Writer) int {
	var args []string
	for _, arg := range os.Args[1:] {
		// The log of what a test reads is one file, which the processes would
		// write over each other. Without it go test keeps no result for a
		// later run, which is right: it does not know what was read.
		if !strings.HasPrefix(arg, "-test.testlogfile") {
			args = append(args, arg)
		}
	}
	var end time.Time
	if d, ok := flag.Lookup("test.timeout").Value.(flag.Getter).Get().(time.Duration); ok && d > 0 {
		end = time.Now().Add(d)
	}
	listed, err := exec.Command(binary, "-test.list=.").Output()
	names := testNames(string(listed))
	if err != nil || len(names) == 0 {
		fmt.Fprintf(out, "FAIL: the tests could not be listed: %v\n", err)
		return 1
	}
	work := make(chan []string)
	var mu sync.Mutex
	var wg sync.WaitGroup
	code := 0
	for range n {
		wg.Go(func() {
			for part := range work {
				run := append(slices.Clone(args), "-test.run=^("+strings.Join(part, "|")+")$")
				ctx, cancel := context.Background(), context.CancelFunc(func() {})
				if !end.IsZero() {
					// The time that is left of the run. The process says
					// itself which test it was in, and is ended a minute
					// later if it does not.
					left := max(time.Until(end), time.Second)
					run = append(run, "-test.timeout="+left.String())
					ctx, cancel = context.WithTimeout(ctx, left+time.Minute)
				}
				cmd := exec.CommandContext(ctx, binary, run...)
				cmd.WaitDelay = 10 * time.Second
				var said bytes.Buffer
				cmd.Stdout, cmd.Stderr = &said, &said
				err := cmd.Run()
				cancel()
				mu.Lock()
				if err != nil {
					code = 1
					fmt.Fprintf(out, "%sFAIL: %v, in the process of %s\n", said.Bytes(), err, strings.Join(part, " "))
				} else {
					// One PASS for the run, at its end.
					out.Write(bytes.TrimSuffix(said.Bytes(), []byte("PASS\n")))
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
	if code == 0 {
		fmt.Fprintln(out, "PASS")
	} else {
		fmt.Fprintln(out, "FAIL")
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

// One process runs the tests where there is no engine, where some tests are
// asked for, and where the variable says one.
func TestWhenTheTestsAreRunByOneProcess(t *testing.T) {
	run := flag.Lookup("test.run")
	before := run.Value.String()
	t.Cleanup(func() { run.Value.Set(before) })
	t.Setenv("TFBRAID_TEST_ENGINE", "tofu")
	t.Setenv(processesVariable, "3")
	run.Value.Set("")
	if n := processes(); n != 3 && !ofMeasuring() {
		t.Errorf("%d processes", n)
	}
	run.Value.Set("TestA")
	if n := processes(); n != 1 {
		t.Errorf("%d processes for -test.run", n)
	}
	run.Value.Set("")
	os.Unsetenv("TFBRAID_TEST_ENGINE")
	if n := processes(); n != 1 {
		t.Errorf("%d processes without an engine", n)
	}
}

// A process that fails fails the run, with what it printed and the names of
// its tests, and the others run all the same. No test is run twice.
func TestAFailureInOneProcessFailsTheRun(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	binary := filepath.Join(dir, "tests")
	script := `#!/bin/sh
for a in "$@"; do
  case $a in
    -test.list=*) printf 'TestA\nTestB\nTestC\nTestD\nTestE\nTestF\nTestG\nTestH\nTestI\n'; exit 0 ;;
    -test.run=*) run=${a#-test.run=} ;;
  esac
done
echo "$run" >>'` + ran + `'
case $run in *TestE*) echo "--- FAIL: TestE"; echo FAIL; exit 1 ;; esac
echo PASS
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := inProcesses(binary, 2, &out); code != 1 {
		t.Errorf("exit %d\n%s", code, out.String())
	}
	said := out.String()
	if !strings.Contains(said, "--- FAIL: TestE") || !strings.Contains(said, "in the process of TestE TestF TestG TestH") || !strings.HasSuffix(said, "FAIL\n") || strings.Contains(said, "PASS") {
		t.Errorf("printed:\n%s", said)
	}
	data, err := os.ReadFile(ran)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(data))
	slices.Sort(got)
	if want := []string{"^(TestA|TestB|TestC|TestD)$", "^(TestE|TestF|TestG|TestH)$", "^(TestI)$"}; !slices.Equal(got, want) {
		t.Errorf("run: %q", got)
	}
}

// ofMeasuring reports whether this run lists the tests or measures them,
// which one process has to do.
func ofMeasuring() bool {
	for _, name := range []string{"test.coverprofile", "test.gocoverdir", "test.cpuprofile", "test.memprofile", "test.trace", "test.bench", "test.fuzz", "test.list"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != "" {
			return true
		}
	}
	return false
}
