package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/yusukensanta/tfbraid/internal/logline"
	"github.com/yusukensanta/tfbraid/internal/tx"
	"github.com/yusukensanta/tfbraid/internal/txrecord"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

func show(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := bareCommand("show", `show [options] <transaction>
  tfbraid show [options] -pr owner/repo#12

Prints everything that the coordinator has about one transaction, for finding
out afterwards what happened: what the registry has of it, its journal event
by event, what it recorded as written and how each write ended, the runs that
worked on it, and the runs of reconcile that put a difference down to it. With
-pr, every transaction of that pull request, the newest first.

It only reads. The registry forgets a transaction a day after it ended; what
is left of it is shown then, and a note says what is not. The coordinator
holds the IDs of objects, and for some types the ID is a secret value. Without
-object-ids no ID of the journal is printed, and a key on a real object reads
as in a report: with the ID for a type that a rule of the policy names, else
with a keyed digest. What the engine printed is in the log of the job and
nowhere else.

The exit code is 0 if anything was found and 1 if not.`, stdout, stderr)
	dir := c.flags.String("dir", ".", "root module `directory`: without -coordinator, its repository and backend say where the coordinator is")
	pr := c.flags.String("pr", "", "show the transactions of this pull request, such as owner/repo#12, in place of one transaction")
	asJSON := c.flags.Bool("json", false, "print one JSON object (docs/spec/transaction.schema.json)")
	objectIDs := c.flags.Bool("object-ids", false, "print every ID of an object, in the journal and in keys on real objects. "+
		"An ID can itself be a secret value: do not put such output in a public place")
	// Options may come after the transaction, too, as for the other commands.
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
	doc, err := func() (txrecord.Document, error) {
		switch {
		case len(rest) > 1:
			return txrecord.Document{}, fmt.Errorf("unexpected argument %q", rest[1])
		case len(rest) == 1 && *pr != "":
			return txrecord.Document{}, errors.New("name the transaction or its pull request with -pr, not both")
		case len(rest) == 0 && *pr == "":
			return txrecord.Document{}, errors.New("name the transaction, or its pull request with -pr")
		}
		if err := c.configure(ctx, *dir, "HEAD", nil, nil); err != nil {
			return txrecord.Document{}, err
		}
		// Opened as status opens it (DESIGN.md 13.6, "Commands that only read").
		store, err := c.coordinator(ctx, true)
		if err != nil {
			return txrecord.Document{}, err
		}
		defer store.Close()
		// The rules of the repository where it can be read, else those of
		// tfbraid, which name no more types: the keys that they decide
		// about are then written with less, never with more. They are read
		// from the commit that the settings are read from (configure): in a
		// job for a pull request that is the base of the pull request.
		policy, err := tx.RepositoryPolicy(ctx, *dir, c.settings)
		if err != nil {
			if policy, err = verify.Builtin(); err != nil {
				return txrecord.Document{}, err
			}
		}
		opt := txrecord.Options{Now: time.Now(), ObjectIDs: *objectIDs, Policy: policy}
		if *pr != "" {
			return txrecord.ReadPR(ctx, store, *pr, opt)
		}
		return txrecord.Read(ctx, store, rest[0], opt)
	}()
	if err != nil {
		logline.Printf(stderr, "tfbraid show: ", "%v", err)
		return exitError
	}
	for _, damaged := range doc.Damaged {
		logline.Printf(stderr, "tfbraid show: ", "warning: %v", damaged)
	}
	if !*asJSON {
		err = doc.Text(stdout)
	} else {
		var out []byte
		if out, err = doc.JSON(); err == nil {
			_, err = stdout.Write(out)
		}
	}
	if err != nil {
		logline.Printf(stderr, "tfbraid show: ", "write the record: %v", err)
		return exitError
	}
	return exitOK
}
