package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	s3coord "github.com/yusukensanta/tfbraid/internal/coord/s3"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

// command holds what all commands share: options, and how a report is shown.
type command struct {
	name           string
	flags          *flag.FlagSet
	stdout, stderr io.Writer
	where          *string
	asJSON         *bool
	markdown       *string
}

func newCommand(name, usage string, stdout, stderr io.Writer) *command {
	c := &command{name: name, flags: flag.NewFlagSet("tfbraid "+name, flag.ContinueOnError), stdout: stdout, stderr: stderr}
	c.flags.SetOutput(stderr)
	c.flags.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n  tfbraid %s\n\nOptions:\n", usage)
		c.flags.PrintDefaults()
	}
	c.where = c.flags.String("coordinator", os.Getenv("TFBRAID_COORDINATOR"),
		"where transactions are registered: s3://bucket/prefix or sqlite:`path` (default: $TFBRAID_COORDINATOR)")
	c.asJSON = c.flags.Bool("json", false, "print the report as JSON (docs/spec/report.schema.json)")
	c.markdown = c.flags.String("markdown", "", "also write the report as a pull request comment to `file`")
	return c
}

// change adds the options that say which change is meant.
func (c *command) change(opt *tx.PlanOptions) {
	base := ""
	if ref := os.Getenv("GITHUB_BASE_REF"); ref != "" {
		base = "origin/" + ref
	}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.flags.StringVar(&opt.Base, "base", base, "`commit` of the base branch (default in GitHub Actions: the base of the pull request)")
	c.flags.StringVar(&opt.Head, "head", "HEAD", "`commit` of the change")
	c.engine(&opt.Engine)
	c.flags.StringVar(&opt.PRRef, "pr", "", "pull request of the change, such as owner/repo#12")
	opt.Log = c.stderr
}

func (c *command) engine(binary *string) {
	c.flags.StringVar(binary, "engine", os.Getenv("TFBRAID_ENGINE"), "terraform or tofu `binary` (default: $TFBRAID_ENGINE, else whichever is installed)")
}

func defaultEngine(binary string) string {
	if binary != "" {
		return binary
	}
	if _, err := exec.LookPath("terraform"); err != nil {
		return "tofu"
	}
	return "terraform"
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
		fmt.Fprintf(c.stderr, "tfbraid %s: %v\n", c.name, err)
		if rep.Result == "" || rep.Result == report.OK {
			failed := report.Failed(c.name, time.Now(), err)
			failed.Transaction, failed.Writes, failed.Findings = rep.Transaction, rep.Writes, rep.Findings
			rep = failed
		} else {
			rep.Error = err.Error()
		}
	}
	if *c.markdown != "" {
		if err := os.WriteFile(*c.markdown, []byte(rep.Markdown()), 0o644); err != nil {
			fmt.Fprintf(c.stderr, "tfbraid %s: %v\n", c.name, err)
			return exitError
		}
	}
	if *c.asJSON {
		out := json.NewEncoder(c.stdout)
		out.SetIndent("", "  ")
		out.Encode(rep)
	} else if err == nil {
		fmt.Fprint(c.stdout, strings.TrimPrefix(rep.Markdown(), report.Marker+"\n"))
	}
	return rep.ExitCode()
}

// coordinator opens the coordinator. A command that only reads asks for no
// right to write (DESIGN.md 13.10).
func (c *command) coordinator(ctx context.Context, readOnly, required bool) (coord.Coordinator, error) {
	where := *c.where
	scheme, rest, _ := strings.Cut(where, ":")
	switch {
	case where == "" && required:
		return nil, errors.New("-coordinator is required: s3://bucket/prefix or sqlite:path")
	case where == "":
		return nil, nil
	case scheme == "sqlite" && rest != "":
		return sqlite.Open(ctx, rest)
	case scheme == "s3" && strings.HasPrefix(rest, "//"):
		bucket, prefix, _ := strings.Cut(strings.TrimPrefix(rest, "//"), "/")
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, err
		}
		client := s3.NewFromConfig(cfg, func(o *s3.Options) {
			// Local and S3-compatible servers rarely serve a host per bucket.
			o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL") != "" || os.Getenv("AWS_ENDPOINT_URL_S3") != ""
		})
		if readOnly {
			return s3coord.OpenReadOnly(client, bucket, prefix)
		}
		return s3coord.Open(ctx, client, bucket, prefix)
	}
	return nil, fmt.Errorf("coordinator %q: want s3://bucket/prefix or sqlite:path", where)
}

func checkChange(opt *tx.PlanOptions) error {
	if opt.Base == "" {
		return errors.New("-base is required: the commit of the base branch, such as origin/main")
	}
	opt.Engine = defaultEngine(opt.Engine)
	return nil
}

func plan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("plan", `plan [options]

Shows what a change would write, what its plan depends on, and whether another
transaction is in the way. It reserves nothing and changes nothing.

The change is the commit -head, merged into -base. Uncommitted changes are not
part of it. Without a coordinator, no conflicts are forecast.`, stdout, stderr)
	var opt tx.PlanOptions
	c.change(&opt)
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		if err := checkChange(&opt); err != nil {
			return report.Report{}, err
		}
		store, err := c.coordinator(ctx, true, false)
		if err != nil {
			return report.Report{}, err
		}
		if store != nil {
			defer store.Close()
			opt.Coordinator = store
		}
		return tx.Plan(ctx, opt)
	})
}

func apply(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("apply", `apply [options]

Plans the change again, reserves what it writes and reads, applies it in a
private workspace, and merges the result into the shared state. Other changes
that do not conflict can be applied at the same time.

The reservation stays until "tfbraid land", which follows the merge of the pull
request. Until then no other change can touch what this one wrote.`, stdout, stderr)
	var opt tx.ApplyOptions
	c.change(&opt.PlanOptions)
	c.flags.StringVar(&opt.Digest, "digest", "", "apply only if the plan has this `digest`, as printed by plan: the plan that was approved")
	c.flags.BoolVar(&opt.AutoApprove, "auto-approve", false, "apply whatever the plan is now")
	c.flags.DurationVar(&opt.Wait, "wait", 0, "how long to queue while another transaction is in the way, such as 15m")
	c.flags.BoolVar(&opt.AllowUntestedEngine, "allow-untested-engine", false, "apply with an engine newer than any that tfbraid was tested with")
	c.flags.StringVar(&opt.TxID, "tx", "", "continue the partial transaction with this `id` (default: the partial one of -pr)")
	opt.Registry = registry.DefaultOptions()
	c.flags.DurationVar(&opt.Registry.Lease, "lease", opt.Registry.Lease, "how long this process may be silent before others take it for dead and it needs recover")
	// Containers often have neither variable; the name is only for the record.
	name := cmp.Or(os.Getenv("GITHUB_ACTOR"), os.Getenv("USER"), "unknown")
	actor := c.flags.String("actor", "human:"+name, "who asks, as `kind:name` with kind human, agent, or system")
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		if err := checkChange(&opt.PlanOptions); err != nil {
			return report.Report{}, err
		}
		kind, who, _ := strings.Cut(*actor, ":")
		if who == "" {
			return report.Report{}, fmt.Errorf("-actor %q: want kind:name, such as agent:claude", *actor)
		}
		opt.Actor = registry.Actor{Kind: kind, Name: who}
		if opt.Registry.Lease < time.Second {
			return report.Report{}, errors.New("-lease must be at least 1s")
		}
		if opt.Digest == "" && !opt.AutoApprove {
			return report.Report{}, errors.New("give the approved plan with -digest, or -auto-approve")
		}
		store, err := c.coordinator(ctx, false, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		opt.Coordinator = store
		return tx.Apply(ctx, opt)
	})
}

func land(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("land", `land [options] [<transaction>]

Ends a transaction after its pull request is merged: brings the outputs that
depend on its changes up to date, and releases its reservation. Run it in the
root module, checked out at the base branch with the merge.`, stdout, stderr)
	opt := tx.LandOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.engine(&opt.Engine)
	c.flags.StringVar(&opt.PRRef, "pr", "", "land the transaction of this pull request, such as owner/repo#12")
	c.flags.BoolVar(&opt.SkipOutputs, "skip-outputs", false, "release without bringing outputs up to date")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		if len(rest) == 1 {
			opt.TxID = rest[0]
		}
		if opt.TxID == "" && opt.PRRef == "" {
			return report.Report{}, errors.New("name the transaction, or its pull request with -pr")
		}
		opt.Engine = defaultEngine(opt.Engine)
		store, err := c.coordinator(ctx, false, true)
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

Lists the transactions that hold a reservation or wait for one.`, stdout, stderr)
	return c.run(ctx, args, 0, func([]string) (report.Report, error) {
		store, err := c.coordinator(ctx, true, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		return tx.Status(ctx, store, time.Now())
	})
}

func recoverTx(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newCommand("recover", `recover [options] <transaction>

Deals with a transaction whose process stopped during the apply. It changes no
real resource: it reads the resources of the transaction again, imports what
was created with a recorded ID, and writes that to the state. Then the
transaction is COMMITTED, or PARTIAL if applying its change again has to
finish it. What may exist without a recorded ID is left to a person.

Run it in the initialized root module. The commits of the transaction must be
in the repository.`, stdout, stderr)
	opt := tx.RecoverOptions{Log: stderr}
	c.flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`, initialized")
	c.engine(&opt.Engine)
	c.flags.BoolVar(&opt.Show, "show", false, "only show what is recorded about the transaction")
	c.flags.BoolVar(&opt.Release, "release", false, "end the transaction and free what it reserved, without looking at anything; only after the state is known to match the real resources")
	return c.run(ctx, args, 1, func(rest []string) (report.Report, error) {
		if len(rest) != 1 {
			return report.Report{}, errors.New("name the transaction")
		}
		opt.TxID = rest[0]
		opt.Engine = defaultEngine(opt.Engine)
		store, err := c.coordinator(ctx, false, true)
		if err != nil {
			return report.Report{}, err
		}
		defer store.Close()
		opt.Coordinator = store
		return tx.Recover(ctx, opt)
	})
}
