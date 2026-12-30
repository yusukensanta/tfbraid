package tx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/coord"
)

// eventApprovalChecked is the event of the journal that says what an attempt
// was approved for, in the style of the marks of the journal (apply.go). Its
// value is a JSON object (approval). It has no address, so whoever reads the
// journal by address passes it over.
const eventApprovalChecked = "approval_checked"

// approval is what an apply was approved for and ran with, as the journal
// keeps it: enough to check afterwards, against the repository, that what
// ran is what was approved (DESIGN.md 13.10). No value of a resource is in
// it.
type approval struct {
	// Epoch is the attempt, as in the marks of the journal.
	Epoch int64 `json:"epoch"`
	// By is "digest" for an apply on the approval of a plan, and
	// "auto-approve" for one that applied whatever the plan was.
	By string `json:"by"`
	// Base and Head are the commits of the transaction, and Tree is the tree
	// of the head by itself: git rev-parse <head>^{tree}. What was applied is
	// the head merged into the base (mergedTree), which is another tree where
	// the head is behind.
	Base string `json:"base"`
	Head string `json:"head"`
	Tree string `json:"tree"`
	// Merged is that other tree, what was applied: the commit of a pull request
	// can be gone after a squash, and the base branch has its tree. A tfbraid
	// from before this field passes it over.
	Merged string `json:"merged,omitempty"`
	// PlanDigest is the digest of the plan that was applied.
	PlanDigest string `json:"plan_digest"`
	// Fetched is the keyed digest of what init fetched, the value that the
	// plan digest covers; absent if init fetched nothing.
	Fetched string `json:"fetched,omitempty"`
	// Rebound are the instances that the attempt gives another provider
	// configuration, written or not (DESIGN.md 13.1, "Another provider"). They
	// are among no records of writes, and a retry and a rollback have to know
	// them. A tfbraid from before this field passes it over.
	Rebound []string `json:"rebound,omitempty"`
	// Inputs are the paths of the files outside git that the attempt ran with
	// (inputPaths), never their content. The list is there and empty for an
	// attempt without any: an event without it is of a tfbraid from before this
	// field, and does not say.
	Inputs []string `json:"inputs"`
}

// reboundBy returns the instances that the attempts of a transaction gave
// another provider configuration, as its journal has them.
func reboundBy(ctx context.Context, c coord.Coordinator, id string) ([]string, error) {
	events, err := c.Events(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the journal of transaction %s: %w", id, err)
	}
	var out []string
	for _, e := range attemptEvents(events) {
		var a approval
		if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil {
			out = union(out, a.Rebound)
		}
	}
	return out, nil
}

// fetchedDigest is the keyed digest of what init fetched (fetchedBy), as the
// plan digest covers it and as the journal records it. Keyed like the
// values: the source of a module can hold a token.
func fetchedDigest(key []byte, fetched string) string {
	keyed := hmac.New(sha256.New, key)
	keyed.Write([]byte(fetched))
	return hex.EncodeToString(keyed.Sum(nil))
}

// approvalOf says what the attempt of this process is approved for.
func (opt ApplyOptions) approvalOf(key []byte, epoch int64, base, head, digest string, p *prepared) approval {
	a := approval{Epoch: epoch, By: "digest", Base: base, Head: head, Tree: p.headTree, Merged: p.mergedTree, PlanDigest: digest, Rebound: p.found.Rebound, Inputs: inputPaths(opt.Inputs)}
	if a.Inputs == nil {
		a.Inputs = []string{}
	}
	if opt.AutoApprove {
		a.By = "auto-approve"
	}
	if p.bound.fetched != "" {
		a.Fetched = "hmac-sha256:" + fetchedDigest(key, p.bound.fetched)
	}
	return a
}

// approved records what the attempt was approved for. Like begin, it has to
// succeed before the engine is started: what is not recorded now cannot be
// told afterwards.
func (j *attemptJournal) approved(ctx context.Context, a approval) error {
	value, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return j.c.AppendEvent(ctx, j.id, coord.Event{At: j.now(), Type: eventApprovalChecked, IDKey: "approval", IDValue: string(value)})
}

// logApproval prints what an apply is about to run with, for whoever reads
// the log of the job afterwards: the commits, the digests, the engine, and
// what init fetched. given is the digest that was passed, or "" with
// -auto-approve.
func (opt ApplyOptions) logApproval(id, what string, a approval, given string, p *prepared) {
	by := "the digest given is " + given
	if a.By == "auto-approve" {
		by = "no digest was given (-auto-approve)"
	}
	opt.logf("%s as transaction %s:", what, id)
	opt.logf("  head commit %s, tree %s", a.Head, a.Tree)
	opt.logf("  base commit %s", a.Base)
	opt.logf("  %s; the digest of the plan is %s", by, a.PlanDigest)
	opt.logf("  engine %s", p.shared)
	// The names below are of the change: each is quoted, so that it is one
	// word of one line whatever it holds.
	if len(p.fetchedBy.providers) == 0 {
		opt.logf("  init selected no provider from a registry")
	}
	for _, provider := range p.fetchedBy.providers {
		opt.logf("  provider %q, version %q", provider[0], provider[1])
	}
	if len(p.fetchedBy.modules) == 0 {
		opt.logf("  init downloaded no module")
	}
	shortened := false
	for _, m := range p.fetchedBy.modules {
		source, cut := withoutCredentials(m.Source)
		shortened = shortened || cut
		if m.Version != "" {
			opt.logf("  module %q from %q, version %q", m.Key, source, m.Version)
		} else {
			opt.logf("  module %q from %q", m.Key, source)
		}
	}
	if shortened {
		opt.logf("  (%s)", sourceCut)
	}
}

// sourceCut is what the log says when it printed less than the source of a
// module.
const sourceCut = "a source is printed without its user, without what follows a number sign, and with nothing of what follows a question mark but ref: " +
	"each of these can hold a credential"

// refInSource is a value of ref in the query of a source that is printed:
// the name of a branch or a tag, or the ID of a commit. Anything else could
// be anything.
var refInSource = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._/+-]{0,199}$`)

// withoutCredentials returns the source of a module without the parts that
// can hold a credential, and reports whether it left something out:
//   - the user information of an address, which is everything up to the last
//     "@" of the authority of a URL, as a URL is read (a password can have an
//     "@" of its own), or of the host of an address like git@host:path;
//   - the fragment;
//   - the query, but for ref, which says what was asked for: it is kept if
//     it has the form of a branch, a tag, or a commit.
//
// A secret in the path of a URL is not known as one and stays.
func withoutCredentials(source string) (string, bool) {
	short, _, _ := strings.Cut(source, "#")
	short, query, _ := strings.Cut(short, "?")
	// Where the address begins: after the scheme of a URL, or else after
	// the name of a getter ("git::").
	start := 0
	if i := strings.Index(short, "://"); i >= 0 {
		start = i + len("://")
	} else if i := strings.LastIndex(short, "::"); i >= 0 {
		start = i + len("::")
	}
	end := len(short)
	if i := strings.Index(short[start:], "/"); i >= 0 {
		end = start + i
	}
	if i := strings.LastIndex(short[start:end], "@"); i >= 0 {
		short = short[:start] + short[start+i+1:]
	}
	for pair := range strings.SplitSeq(query, "&") {
		if ref, ok := strings.CutPrefix(pair, "ref="); ok && refInSource.MatchString(ref) {
			short += "?ref=" + ref
			break
		}
	}
	return short, short != source
}
