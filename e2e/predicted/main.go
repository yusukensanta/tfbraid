// Command predicted checks the built-in policy for AWS against what the AWS
// provider does (DESIGN.md 6, "Real-ID prediction").
//
//	AWS_ENDPOINT_URL=http://127.0.0.1:5000 go run ./e2e/predicted
//
// It applies the configurations in cases/ with the real provider against moto,
// an emulator of AWS, records every call that the provider makes, and fails
// when a call changes an object that the `real:` keys of the plan do not
// claim. What a call changes is in api.txt, which is written from the
// documentation of AWS and not from the policy.
//
// It needs moto at the address, terraform or tofu ($TFBRAID_ENGINE), and what
// that needs to install hashicorp/aws. It resets moto, and it never talks to
// AWS: the address must be one of loopback, and requests for any other are
// refused.
package main

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

//go:embed cases attempts
var caseFiles embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "predicted:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("predicted", flag.ContinueOnError)
	only := flags.String("case", "", "run only these directories of cases/ and attempts/, separated by commas; what needs all of them is not checked then")
	without := flags.String("without", "", "take the rule of this type out of the policy, to see the run fail")
	parallel := flags.Int("parallel", 12, "how many cases run at the same time")
	keep := flags.String("keep", "", "write the files and logs of the run to this directory and leave them there")
	if err := flags.Parse(args); err != nil {
		return err
	}
	emulator, err := loopback(os.Getenv("AWS_ENDPOINT_URL"))
	if err != nil {
		return err
	}
	engine, err := findEngine()
	if err != nil {
		return err
	}
	c, err := newCheck(*without)
	if err != nil {
		return err
	}
	all, err := loadCases()
	if err != nil {
		return err
	}
	if *only != "" {
		names := strings.Split(*only, ",")
		all = slices.DeleteFunc(all, func(c testCase) bool { return !slices.Contains(names, c.Name) })
		if len(all) != len(names) {
			return fmt.Errorf("-case %s: %d of these exist", *only, len(all))
		}
	}
	made, err := makeMaterial()
	if err != nil {
		return err
	}
	work := *keep
	if work == "" {
		if work, err = os.MkdirTemp("", "predicted"); err != nil {
			return err
		}
		defer os.RemoveAll(work)
	}
	if err := resetMoto(ctx, emulator); err != nil {
		return err
	}
	steps, broken := runCases(ctx, all, runner{engine: engine, work: work, emulator: emulator, made: made}, *parallel, out)
	problems, err := c.compare(steps, *only == "" && *without == "" && broken == nil, out)
	if err != nil {
		return err
	}
	for _, p := range problems {
		fmt.Fprintln(out, "FAILED:", p)
	}
	if len(problems) > 0 || broken != nil {
		return fmt.Errorf("%d problems, %w", len(problems), cmp.Or(broken, errors.New("and every case ran")))
	}
	fmt.Fprintln(out, "every other write call was predicted")
	return nil
}

// runCases runs the cases side by side, and returns their steps in the order
// of the cases.
func runCases(ctx context.Context, all []testCase, r runner, parallel int, out io.Writer) ([]applied, error) {
	results, failures := make([][]applied, len(all)), make([]error, len(all))
	var group errgroup.Group
	group.SetLimit(parallel)
	var mu sync.Mutex // of out
	for i, c := range all {
		group.Go(func() error {
			start := time.Now()
			results[i], failures[i] = r.run(ctx, c)
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprintf(out, "%s: %d steps in %s\n", c.Name, len(results[i]), time.Since(start).Round(time.Second))
			if failures[i] != nil {
				fmt.Fprintf(out, "FAILED: %v\n", failures[i])
				failures[i] = fmt.Errorf("the case %s did not run to its end", c.Name)
			}
			return nil
		})
	}
	group.Wait()
	return slices.Concat(results...), errors.Join(failures...)
}

// loopback reads the address of the emulator and refuses any that is not on
// this machine: the calls of a run must not be able to reach AWS.
func loopback(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || address == "" {
		return nil, errors.New("set AWS_ENDPOINT_URL to the address of moto, such as http://127.0.0.1:5000")
	}
	// A name, even localhost, is what a resolver makes of it.
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("AWS_ENDPOINT_URL is %s; it must be http:// and an IP address of loopback, so that nothing can reach AWS", address)
	}
	return u, nil
}

// resetMoto empties the emulator. The address is one that only moto answers,
// so this also shows that it is moto which listens there.
func resetMoto(ctx context.Context, emulator *url.URL) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, emulator.JoinPath("moto-api", "reset").String(), nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return fmt.Errorf("no emulator: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s is not moto: POST /moto-api/reset gives %s", emulator, resp.Status)
	}
	return nil
}

func findEngine() (string, error) {
	if name := os.Getenv("TFBRAID_ENGINE"); name != "" {
		return exec.LookPath(name)
	}
	for _, name := range []string{"terraform", "tofu"} {
		if found, err := exec.LookPath(name); err == nil {
			return found, nil
		}
	}
	return "", errors.New("neither terraform nor tofu is in the PATH; name one with TFBRAID_ENGINE")
}

// testCase is one directory of cases/ or attempts/. What is in parents.tf
// exists before and after what is in children.tf, so that the plans of the
// children know the IDs of their parents: a parent that the same plan creates
// needs no key, and would hide that one is missing.
type testCase struct {
	Name    string
	Files   map[string]string
	Attempt bool
	Account string // at the emulator
}

func loadCases() ([]testCase, error) {
	var out []testCase
	for _, root := range []string{"cases", "attempts"} {
		dirs, err := caseFiles.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			c := testCase{Name: d.Name(), Files: map[string]string{}, Attempt: root == "attempts"}
			for _, name := range []string{"parents.tf", "children.tf"} {
				data, err := caseFiles.ReadFile(path.Join(root, d.Name(), name))
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, err
				}
				c.Files[name] = string(data)
			}
			out = append(out, c)
		}
	}
	// The whole run cannot be shorter than its longest case.
	slices.SortStableFunc(out, func(a, b testCase) int { return cmp.Compare(rank(a), rank(b)) })
	for i := range out {
		out[i].Account = fmt.Sprintf("%012d", 100000000000+i)
	}
	return out, nil
}

// slowest are the cases in which the provider waits longest, for a time that
// it has built in: they start first.
var slowest = []string{"memorydb", "rds", "rds-cluster", "queues", "topics", "databases", "s3"}

func rank(c testCase) int {
	if i := slices.Index(slowest, c.Name); i >= 0 {
		return i
	}
	return len(slowest)
}

// steps are the applies of a case: the parents, the children beside them, an
// update of all, the end of the children, and the end of the parents. Those of
// an attempt are the same. It ends with the first of them that fails, which
// the parents alone may not.
func (c testCase) steps() []step {
	parents, both := []string{"parents.tf"}, []string{"parents.tf", "children.tf"}
	_, hasParents := c.Files["parents.tf"]
	_, hasChildren := c.Files["children.tf"]
	var out []step
	add := func(needed bool, name string, files []string, v string) {
		if needed {
			out = append(out, step{Name: c.Name + ", " + name, Files: files, V: v, Attempt: c.Attempt && name != "parents"})
		}
	}
	add(hasParents, "parents", parents, "1")
	add(hasChildren, "children", both, "1")
	add(true, "update", both, "2")
	add(hasChildren && hasParents, "children destroyed", parents, "2")
	add(true, "all destroyed", nil, "2")
	return out
}

// runner is what the cases of a run share.
type runner struct {
	engine, work string
	emulator     *url.URL
	made         material
}

func (r runner) run(ctx context.Context, c testCase) ([]applied, error) {
	dir := filepath.Join(r.work, c.Name)
	// Not into a directory that is there: it would have a state.
	if err := errors.Join(os.MkdirAll(r.work, 0o700), os.Mkdir(dir, 0o700)); err != nil {
		return nil, err
	}
	recorder, err := newRecorder(r.emulator, c.Account)
	if err != nil {
		return nil, err
	}
	defer recorder.close()
	w, err := openWorkspace(ctx, r.engine, dir, c.Files, recorder, r.made)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.Name, err)
	}
	var out []applied
	for _, s := range c.steps() {
		done, err := w.apply(ctx, s)
		if err != nil {
			return out, fmt.Errorf("%s: %w", s.Name, err)
		}
		out = append(out, done)
		if done.Failed != nil {
			break // an attempt, as it was expected
		}
	}
	return out, nil
}
