package tx

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	// of the configuration that was applied as the head:
	// git rev-parse <head>^{tree}.
	Base string `json:"base"`
	Head string `json:"head"`
	Tree string `json:"tree"`
	// PlanDigest is the digest of the plan that was applied.
	PlanDigest string `json:"plan_digest"`
	// Fetched is the keyed digest of what init fetched, the value that the
	// plan digest covers; absent if init fetched nothing.
	Fetched string `json:"fetched,omitempty"`
}

// fetchedDigest is the keyed digest of what init fetched (fetched), as the
// plan digest covers it and as the journal records it. Keyed like the
// values: the source of a module can hold a token.
func fetchedDigest(key []byte, fetched string) string {
	keyed := hmac.New(sha256.New, key)
	keyed.Write([]byte(fetched))
	return hex.EncodeToString(keyed.Sum(nil))
}

// approvalOf says what the attempt of this process is approved for.
func (opt ApplyOptions) approvalOf(key []byte, epoch int64, base, head, digest string, p *prepared) approval {
	a := approval{Epoch: epoch, By: "digest", Base: base, Head: head, Tree: p.headTree, PlanDigest: digest}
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
	if len(p.fetchedBy.providers) == 0 {
		opt.logf("  init selected no provider from a registry")
	}
	for _, provider := range p.fetchedBy.providers {
		opt.logf("  provider %s %s", provider[0], provider[1])
	}
	if len(p.fetchedBy.modules) == 0 {
		opt.logf("  init downloaded no module")
	}
	shortened := false
	for _, m := range p.fetchedBy.modules {
		source, cut := withoutCredentials(m.Source)
		shortened = shortened || cut
		version := ""
		if m.Version != "" {
			version = ", version " + m.Version
		}
		opt.logf("  module %s from %s%s", m.Key, source, version)
	}
	if shortened {
		opt.logf("  (a source is printed without the user and without what follows a question mark: either can hold a credential)")
	}
}

// userInSource is the user information of an address in the source of a
// module: what stands before an "@", at the start, after the "::" of a
// getter, or after the "//" of a URL.
var userInSource = regexp.MustCompile(`(^|::|//)[^/@]*@`)

// withoutCredentials returns the source of a module without the parts that
// can hold a credential: the user information of a URL, and its query. It
// reports whether it left something out.
func withoutCredentials(source string) (string, bool) {
	short, _, _ := strings.Cut(source, "?")
	short = userInSource.ReplaceAllString(short, "$1")
	return short, short != source
}
