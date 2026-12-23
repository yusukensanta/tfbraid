package main

import (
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
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/tx"
)

const planUsage = `Usage:
  tfbraid plan [options]

Shows what a change would write, what its plan depends on, and whether another
transaction is in the way. It reserves nothing and changes nothing.

The change is the commit -head, merged into -base. Uncommitted changes are not
planned. Run it in an initialized root module of a git work tree.

Options:
`

func plan(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("tfbraid plan", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(stderr, planUsage)
		flags.PrintDefaults()
	}
	defaultBase := ""
	if ref := os.Getenv("GITHUB_BASE_REF"); ref != "" {
		defaultBase = "origin/" + ref
	}
	opt := tx.PlanOptions{Log: stderr}
	flags.StringVar(&opt.Dir, "dir", ".", "root module `directory`")
	flags.StringVar(&opt.Base, "base", defaultBase, "`commit` of the base branch (default in GitHub Actions: the base of the pull request)")
	flags.StringVar(&opt.Head, "head", "HEAD", "`commit` to plan")
	flags.StringVar(&opt.Engine, "engine", os.Getenv("TFBRAID_ENGINE"), "terraform or tofu `binary` (default: $TFBRAID_ENGINE, else whichever is installed)")
	flags.StringVar(&opt.PRRef, "pr", "", "pull request, such as owner/repo#12, to show in reports of others")
	where := flags.String("coordinator", os.Getenv("TFBRAID_COORDINATOR"),
		"where transactions are registered: s3://bucket/prefix or sqlite:`path` (default: $TFBRAID_COORDINATOR; without it, no conflicts are forecast)")
	asJSON := flags.Bool("json", false, "print the report as JSON (docs/spec/report.schema.json)")
	markdown := flags.String("markdown", "", "also write the report as a pull request comment to `file`")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitError
	}

	rep, err := func() (report.Report, error) {
		switch {
		case flags.NArg() > 0:
			return report.Report{}, fmt.Errorf("unexpected argument %q", flags.Arg(0))
		case opt.Base == "":
			return report.Report{}, errors.New("-base is required: the commit of the base branch, such as origin/main")
		}
		if opt.Engine == "" {
			opt.Engine = "terraform"
			if _, err := exec.LookPath(opt.Engine); err != nil {
				opt.Engine = "tofu"
			}
		}
		c, err := openCoordinator(ctx, *where)
		if err != nil {
			return report.Report{}, err
		}
		if c != nil {
			defer c.Close()
			opt.Coordinator = c
		}
		return tx.Plan(ctx, opt)
	}()
	if err != nil {
		fmt.Fprintf(stderr, "tfbraid plan: %v\n", err)
		rep = report.Failed("plan", time.Now(), err)
	}
	if *markdown != "" {
		if err := os.WriteFile(*markdown, []byte(rep.Markdown()), 0o644); err != nil {
			fmt.Fprintf(stderr, "tfbraid plan: %v\n", err)
			return exitError
		}
	}
	if *asJSON {
		out := json.NewEncoder(stdout)
		out.SetIndent("", "  ")
		out.Encode(rep)
	} else if err == nil {
		fmt.Fprint(stdout, strings.TrimPrefix(rep.Markdown(), report.Marker+"\n"))
	}
	return rep.ExitCode()
}

// openCoordinator opens the coordinator for reading. It returns nil for "".
func openCoordinator(ctx context.Context, where string) (coord.Coordinator, error) {
	scheme, rest, _ := strings.Cut(where, ":")
	switch {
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
		// A plan job has no right to write (DESIGN.md 13.10).
		return s3coord.OpenReadOnly(client, bucket, prefix)
	}
	return nil, fmt.Errorf("coordinator %q: want s3://bucket/prefix or sqlite:path", where)
}
