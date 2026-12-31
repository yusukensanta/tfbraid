// Package report is the output of tfbraid commands: one JSON document that
// follows docs/spec/report.schema.json, and its rendering for a pull request.
package report

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/logline"
)

// Results of a command, with their exit codes (DESIGN.md 13.11).
const (
	OK             = "ok"
	Blocked        = "blocked"
	NeedsAttention = "needs_attention"
	Unsupported    = "unsupported"
	Error          = "error"
)

// Report is what one command did or found.
type Report struct {
	SchemaVersion string       `json:"schema_version"`
	Command       string       `json:"command"`
	Result        string       `json:"result"`
	GeneratedAt   time.Time    `json:"generated_at"`
	Error         string       `json:"error,omitempty"`
	Engine        string       `json:"engine,omitempty"`
	BaseSHA       string       `json:"base_sha,omitempty"`
	HeadSHA       string       `json:"head_sha,omitempty"`
	Transaction   *Transaction `json:"transaction,omitempty"`
	// ApplyCommand is, for a plan with a digest, the apply that an approval
	// of the plan allows, as argv: with the commit that was planned and the
	// digest. The options that say where and for whom are those of the plan.
	ApplyCommand []string `json:"apply_command,omitempty"`
	Writes       []Write  `json:"writes,omitempty"`
	Footprint    []Key    `json:"footprint,omitempty"`
	// TypesWithoutRule are the resource types of the writes for which the
	// policy has no rule, sorted, each once (DESIGN.md 13.4). It is what
	// the change is, and no finding: nothing is refused for it.
	TypesWithoutRule []string  `json:"types_without_rule,omitempty"`
	Findings         []Finding `json:"findings,omitempty"`
	// Transactions is the answer of the status command.
	Transactions []TxInfo `json:"transactions,omitempty"`
	// Query is what status was asked to list, with -actor or -pr.
	Query *Query `json:"query,omitempty"`
	// Reconciliation is the summary of the reconcile command.
	Reconciliation *Reconciliation `json:"reconciliation,omitempty"`
	// Rollback is the summary of the rollback command.
	Rollback *Rollback `json:"rollback,omitempty"`
	// Mode is the mode of the coordinator, where the command asked for it.
	Mode *Mode `json:"mode,omitempty"`
}

// Mode says whether reservations are made in aggressive or in strict mode, and
// why (DESIGN.md 13.9). It is strict if the coordinator or the file says so.
type Mode struct {
	Effective  string `json:"effective"`
	Stored     string `json:"stored"`     // in the coordinator
	Configured string `json:"configured"` // in .tfbraid/config.yaml of the base branch
	// LastChange is the last switch of the stored mode. Absent if there was
	// none.
	LastChange *ModeChange `json:"last_change,omitempty"`
	// Current is what the next switch is decided by, as it is now: for the
	// mode command, and for a run of reconcile that computed it.
	Current *DriftCount `json:"current,omitempty"`
	// Changes are the latest switches, the newest last: for the mode command.
	Changes []ModeChange `json:"changes,omitempty"`
}

// ModeChange is one switch of the stored mode.
type ModeChange struct {
	To     string      `json:"to"`
	At     time.Time   `json:"at"`
	Seq    int64       `json:"seq"`
	Actor  string      `json:"actor"`
	Reason string      `json:"reason,omitempty"` // of a person who switched back
	Drift  *DriftCount `json:"drift,omitempty"`  // what a switch to strict was made for
}

// DriftCount is what the drift repair rate is computed from.
type DriftCount struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Landed  int       `json:"landed"`
	Drifted int       `json:"drifted"`
	Missing int       `json:"missing"` // log positions that the history has lost
	Causes  []string  `json:"causes,omitempty"`
}

// Rollback says what a rollback is of, and how far it restored what was
// there before (DESIGN.md 13.8). The findings name the addresses.
type Rollback struct {
	// Reverts is the transaction that is rolled back, and PRRef its pull
	// request.
	Reverts string `json:"reverts"`
	PRRef   string `json:"pr_ref,omitempty"`
	// RevertCommit is the base branch without the change of the transaction:
	// the configuration that the rollback applies. No branch has the commit
	// until someone puts it there, and the rollback lands after that. Absent
	// if the base branch does not have the change, and is applied as it is.
	RevertCommit string `json:"revert_commit,omitempty"`
	// TookOver says that the transaction still held its reservation, and that
	// the rollback holds it now. The transaction is LANDED.
	TookOver bool `json:"took_over"`
	// Compared says that the state was compared with the digests from before
	// the transaction. It is false while the rollback is not done. Of the
	// resource instances that the transaction wrote, Restored are in the
	// state as they were before it, and Differing are not (NOT_RESTORED).
	Compared  bool `json:"compared"`
	Restored  int  `json:"restored"`
	Differing int  `json:"differing"`
}

// Reconciliation counts what a run of reconcile looked at (DESIGN.md 13.9).
// The findings name the addresses.
type Reconciliation struct {
	// Seq is the position of the log that the run began at. What ended up to
	// there was compared; what was in flight was left out.
	Seq int64 `json:"seq"`
	// LastVerifiedSeq is the position that the run before verified. Absent if
	// there was none.
	LastVerifiedSeq *int64 `json:"last_verified_seq,omitempty"`
	// Serial is the serial of the state that was compared.
	Serial int64 `json:"serial"`
	DryRun bool  `json:"dry_run"`
	// Checked are the resource instances that were compared. Of these,
	// Drifted were not in the state as they really are, and Repaired of those
	// are now. ConfigDifferences are not as the configuration wants them.
	Checked           int `json:"checked"`
	Drifted           int `json:"drifted"`
	Repaired          int `json:"repaired"`
	ConfigDifferences int `json:"config_differences"`
	// RepresentationOnly of the checked ones were in the state in another
	// form than the provider reads them: a null value where the other has an
	// empty collection. Nobody changed them, so they are not among Drifted or
	// Repaired, and no STATE_DRIFT names them. One that is not as the
	// configuration wants it either is among ConfigDifferences and in a
	// CONFIG_DRIFT finding. A run that is no dry run has brought the state up
	// to date there as well, and counts what it read then; a dry run counts
	// what the plan lists.
	RepresentationOnly int `json:"representation_only"`
	// Applied are the ConfigDifferences that the run repaired by applying the
	// base branch (reconcile -apply).
	Applied int `json:"applied"`
	// Skipped differ, and were left alone because a transaction is in flight.
	Skipped int `json:"skipped"`
	// StateRepairTx is the transaction that brought the state up to date. It
	// is also the transaction of the report, unless the run planned or
	// applied a repair of the base branch: then that one is.
	StateRepairTx string `json:"state_repair_tx,omitempty"`
	// Recorded says that the log now has Seq as a verified position. It is
	// false for a dry run, and for a position that an earlier run verified.
	Recorded bool `json:"recorded"`
}

// TxInfo describes a transaction that holds or waits for a footprint.
type TxInfo struct {
	ID     string    `json:"id"`
	Kind   string    `json:"kind,omitempty"`
	Status string    `json:"status"`
	PRRef  string    `json:"pr_ref,omitempty"`
	Actor  string    `json:"actor,omitempty"`
	Since  time.Time `json:"since"`
	Writes []string  `json:"writes,omitempty"`
	// These are in the list of a query: the commit of the change, when the
	// status changed last, and in which roles the actor that was asked for
	// has to do with the transaction.
	HeadSHA string     `json:"head_sha,omitempty"`
	Updated *time.Time `json:"updated,omitempty"`
	Roles   []string   `json:"roles,omitempty"`
}

// Query is what a list of transactions was asked for.
type Query struct {
	Actor string `json:"actor,omitempty"`
	PRRef string `json:"pr_ref,omitempty"`
	// Since: transactions that hold nothing are listed if their status
	// changed at this time or later.
	Since time.Time `json:"since"`
	// Incomplete says that records of the history or journals could not be
	// read, so the list may lack transactions or roles.
	Incomplete bool `json:"incomplete,omitempty"`
}

// New returns an empty report of a command.
func New(command string, now time.Time) Report {
	return Report{SchemaVersion: "1", Command: command, Result: OK, GeneratedAt: now.UTC().Truncate(time.Second)}
}

// Failed returns the report of a command that ended with an error.
func Failed(command string, now time.Time, err error) Report {
	r := New(command, now)
	r.Result, r.Error = Error, err.Error()
	return r
}

// ExitCode returns the exit code that belongs to the result.
func (r Report) ExitCode() int {
	switch r.Result {
	case OK:
		return 0
	case Blocked:
		return 3
	case NeedsAttention:
		return 4
	case Unsupported:
		return 5
	}
	return 1
}

type Transaction struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	PRRef      string `json:"pr_ref,omitempty"`
	BaseSerial int64  `json:"base_serial"`
	PlanDigest string `json:"plan_digest"`
}

type Write struct {
	Address       string   `json:"address"`
	Action        string   `json:"action"`
	Origin        string   `json:"origin"`
	ChangedPaths  []string `json:"changed_paths,omitempty"`
	RollbackClass string   `json:"rollback_class"`
}

type Key struct {
	Key    string `json:"key"`
	Mode   string `json:"mode"`
	Reason string `json:"reason,omitempty"`
}

type Finding struct {
	Code          string   `json:"code"`
	Blocking      bool     `json:"blocking"`
	Message       string   `json:"message"`
	Keys          []Key    `json:"keys,omitempty"`
	Addresses     []string `json:"addresses,omitempty"`
	ConflictsWith []TxRef  `json:"conflicts_with,omitempty"`
	// Cause is the likely cause of a difference that reconcile found.
	Cause       *Cause   `json:"cause,omitempty"`
	NextActions []Action `json:"next_actions"`
}

// Cause is what a difference is put down to (DESIGN.md 13.9).
type Cause struct {
	// Kind is transaction, outside for a change that no transaction made, or
	// unknown if the log no longer has the transactions to tell.
	Kind  string `json:"kind"`
	Tx    string `json:"tx,omitempty"`
	PRRef string `json:"pr_ref,omitempty"`
	// By says how the transaction names the address: writes for its recorded
	// writes, footprint for a write in its footprint, read for a read there.
	By string `json:"by,omitempty"`
}

// MarshalJSON writes next_actions as an array even when there is none: the
// schema requires it, and an agent can then iterate without a check.
func (f Finding) MarshalJSON() ([]byte, error) {
	type plain Finding
	if f.NextActions == nil {
		f.NextActions = []Action{}
	}
	return json.Marshal(plain(f))
}

type TxRef struct {
	Tx     string `json:"tx"`
	Status string `json:"status"`
	PRRef  string `json:"pr_ref,omitempty"`
}

type Action struct {
	Action         string   `json:"action"`
	AfterTx        []string `json:"after_tx,omitempty"`
	SplitAddresses []string `json:"split_addresses,omitempty"`
	Command        []string `json:"command,omitempty"`
	// NotBefore is the time before which the action is not worth trying:
	// zero where tfbraid knows none, which is the rule. It is a time that
	// the coordinator has on record, the end of a lease or of a place in the
	// queue, as whole seconds in UTC, and never one that tfbraid worked out
	// from how long something takes (DESIGN.md 13.11, "When to try again").
	NotBefore time.Time `json:"not_before,omitzero"`
}

// Until returns the first whole second after t, in UTC: the form of
// Action.NotBefore for something that holds up to and including t, as a lease
// does. A report has whole seconds, and the second that t is in would be too
// early by its fraction.
//
// It returns the zero time, which is no time in a report, where that second
// cannot be written: RFC 3339 has four digits for the year, and a lease that
// a store has with an end in the last second of the year 9999 would give a
// time that no report can carry. The action then has no time, as wherever
// tfbraid knows none.
func Until(t time.Time) time.Time {
	u := t.UTC().Truncate(time.Second).Add(time.Second)
	if y := u.Year(); y < 0 || y > 9999 {
		return time.Time{}
	}
	return u
}

// has reports whether the report has a finding with the given code.
func (r Report) has(code string) bool {
	for _, f := range r.Findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

// wholeState returns why the change of the report holds the whole state, as
// its footprint says it, or "" if it does not or gives no reason.
func (r Report) wholeState() string {
	for _, k := range r.Footprint {
		if k.Key == "*" {
			return k.Reason
		}
	}
	return ""
}

// rebound returns how many resources of the footprint can get another provider
// configuration, written or not.
func (r Report) rebound() int {
	n := 0
	for _, k := range r.Footprint {
		if strings.HasPrefix(k.Key, "addr:") && strings.HasSuffix(k.Reason, footprint.Rebound) {
			n++
		}
	}
	return n
}

// Marker starts a comment of tfbraid, so that it can be found and replaced.
const Marker = "<!-- tfbraid -->"

// maxRows limits the table of a comment. GitHub refuses very long comments.
const maxRows = 100

// maxTypes limits the list of the types without a rule in a comment. The
// JSON report has them all.
const maxTypes = 20

// withoutRule writes which resource types of the change have no rule, and
// what follows from that. A type is a name from the plan: a code span.
func (r Report) withoutRule(b *strings.Builder) {
	n := len(r.TypesWithoutRule)
	if n == 0 {
		return
	}
	shown := make([]string, 0, maxTypes)
	for _, t := range r.TypesWithoutRule[:min(n, maxTypes)] {
		shown = append(shown, code(t))
	}
	types := "types"
	if n == 1 {
		types = "type"
	}
	fmt.Fprintf(b, "\nNo rule of the policy for %d resource %s of this change: %s", n, types, strings.Join(shown, ", "))
	if n > maxTypes {
		fmt.Fprintf(b, ", and %d more in the JSON report", n-maxTypes)
	}
	b.WriteString(". Of such an object tfbraid knows the object itself and not what else it touches, " +
		"so a conflict with another change on a real object can go unfound before the apply, and reconciliation is what finds it.")
	if r.Mode != nil && r.Mode.Effective == "strict" {
		b.WriteString(" In strict mode, changes to resources of one such type run one at a time.")
	}
	b.WriteString("\n")
}

// code renders text that is not tfbraid's own wording, such as an address or
// the name of a file, so that it cannot act as Markdown or HTML: as a code
// span. A span ends at a backtick, so the text gets none; it has no line
// break, which would end a paragraph or a row; and no bar, which would end a
// cell of a table before the span is looked at. The same text goes to a
// terminal, so every other character that is not printable is written out.
func code(s string) string {
	s = strings.NewReplacer("`", "'", "|", "¦", "\n", " ", "\r", " ").Replace(s)
	return "`" + logline.OneLine(s) + "`"
}

// plainWord is a word that a shell takes as it is.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shell writes a command for whoever copies it into a shell. An address can
// hold anything in the key of an instance, so each word that is not plain is in
// single quotes, in which nothing is expanded.
func shell(argv []string) string {
	words := make([]string, len(argv))
	for i, w := range argv {
		if words[i] = w; !plainWord.MatchString(w) {
			words[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
	}
	return strings.Join(words, " ")
}

// fenced renders text that is not tfbraid's own wording, with its lines, as
// a code block. Only a line of at least as many backticks as the fence has
// ends the block, so the fence is longer than every run of them in the text.
func fenced(s string) string {
	fence, run := 3, 0
	for _, r := range s {
		if r != '`' {
			run = 0
			continue
		}
		if run++; run >= fence {
			fence = run + 1
		}
	}
	marks := strings.Repeat("`", fence)
	return marks + "\n" + strings.TrimRight(strings.ReplaceAll(s, "\r", ""), "\n") + "\n" + marks + "\n"
}

// queried writes the list of a query. Its names came from outside, so all of
// them are written by code.
func (r Report) queried(b *strings.Builder) {
	name := code
	var of []string
	if r.Query.Actor != "" {
		of = append(of, "actor "+name(r.Query.Actor))
	}
	if r.Query.PRRef != "" {
		of = append(of, "pull request "+name(r.Query.PRRef))
	}
	fmt.Fprintf(b, "Transactions of %s: those that hold or wait for a reservation, and those whose status changed since %s. "+
		"An actor is what the job said with -actor, which proves nothing.\n\n", strings.Join(of, " and "), r.Query.Since.UTC().Format("2006-01-02 15:04Z"))
	if r.Query.Incomplete {
		b.WriteString("**Stored records could not be read, so this list may be incomplete.**\n\n")
	}
	if len(r.Transactions) == 0 {
		b.WriteString("None found.\n")
		return
	}
	b.WriteString("| Transaction | Status | Pull request | By | Commit | Created | Last change | Role |\n|---|---|---|---|---|---|---|---|\n")
	for _, t := range r.Transactions {
		updated := ""
		if t.Updated != nil {
			updated = t.Updated.UTC().Format("2006-01-02 15:04Z")
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s |\n", name(t.ID), name(t.Status), name(t.PRRef), name(t.Actor), name(t.HeadSHA),
			t.Since.UTC().Format("2006-01-02 15:04Z"), updated, strings.Join(t.Roles, ", "))
	}
}

// Markdown renders the report as a comment for a pull request.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### tfbraid %s: %s\n\n", Marker, r.Command, strings.ReplaceAll(r.Result, "_", " "))
	if r.Error != "" {
		b.WriteString(fenced(r.Error))
	}
	count := map[string]int{}
	for _, w := range r.Writes {
		count[w.Action]++
	}
	var summary []string
	for _, action := range []string{"create", "update", "replace", "delete", "forget", "import"} {
		if count[action] > 0 {
			summary = append(summary, fmt.Sprintf("%d to %s", count[action], action))
		}
	}
	if rc := r.Reconciliation; rc != nil {
		fmt.Fprintf(&b, "Compared %d resources at log position %d: %d were not in the state as they really are (%d repaired), "+
			"%d differ from the configuration", rc.Checked, rc.Seq, rc.Drifted, rc.Repaired, rc.ConfigDifferences)
		if rc.Applied > 0 {
			fmt.Fprintf(&b, " (%d repaired by applying the base branch)", rc.Applied)
		}
		fmt.Fprintf(&b, ", %d were left alone because a transaction is in flight.\n", rc.Skipped)
		if rc.RepresentationOnly > 0 {
			// Said apart: it is no difference that anyone made.
			fmt.Fprintf(&b, "\n%d more were in the state in another form than the provider reads them, a null value against an empty collection. "+
				"Nobody changed them", rc.RepresentationOnly)
			if rc.DryRun {
				b.WriteString(".\n")
			} else {
				b.WriteString("; the state is up to date there now.\n")
			}
		}
		if rc.DryRun {
			b.WriteString("\nDry run: nothing was changed or recorded.\n")
		}
	}
	switch {
	case len(summary) > 0 && r.Command == "reconcile":
		// After what the run found: what its repair of the base branch writes.
		fmt.Fprintf(&b, "\nThe base branch applied to what differs: %s.\n\n| Action | Resource | Changes | Why | Rollback |\n|---|---|---|---|---|\n", strings.Join(summary, ", "))
	case len(summary) > 0:
		fmt.Fprintf(&b, "%s.\n\n| Action | Resource | Changes | Why | Rollback |\n|---|---|---|---|---|\n", strings.Join(summary, ", "))
	case r.Result == OK && (r.Command == "plan" || r.Command == "apply" || r.Command == "rollback") && !r.has("MERGED_NOT_APPLIED"):
		// Not for a change that is in its base already and may be in no
		// resource: the plan had nothing to compare, and its note says so.
		if why := r.wholeState(); why != "" {
			// A change that writes no resource can still have something to
			// apply: one that only moves objects to other addresses writes
			// the state. The reason says which it is.
			fmt.Fprintf(&b, "No resource is created, changed, or destroyed. The change is one of the whole state all the same (%s), "+
				"and it is applied and landed like any other.\n", code(why))
		} else if r.rebound() > 0 {
			b.WriteString("No resource is created, changed, or destroyed. The change is applied and landed like any other.\n")
		} else {
			b.WriteString("No changes to apply.\n")
		}
	}
	why := map[string]string{
		"diff": "this change", "pending": "already on the base branch, not applied yet", "drift": "the real resource differs from the state",
	}
	for i, w := range r.Writes {
		if i == maxRows {
			fmt.Fprintf(&b, "\n%d more are in the JSON report.\n", len(r.Writes)-maxRows)
			break
		}
		changed := make([]string, len(w.ChangedPaths))
		for i, p := range w.ChangedPaths {
			changed[i] = code(p)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", w.Action, code(w.Address), strings.Join(changed, ", "), why[w.Origin], w.RollbackClass)
	}
	if n := r.rebound(); n > 0 {
		fmt.Fprintf(&b, "\n%d resources can get another provider configuration, such as another alias. "+
			"Each was read through it, and the state gets its name.\n", n)
	}
	r.withoutRule(&b)
	if rb := r.Rollback; rb != nil {
		fmt.Fprintf(&b, "\nRollback of transaction %s", code(rb.Reverts))
		if rb.PRRef != "" {
			fmt.Fprintf(&b, " of %s", code(rb.PRRef))
		}
		b.WriteString(".")
		if rb.Compared {
			fmt.Fprintf(&b, " Of the %d resources that it wrote, %d are in the state as they were before it, and %d are not.",
				rb.Restored+rb.Differing, rb.Restored, rb.Differing)
		}
		if rb.TookOver {
			b.WriteString(" The rollback took over its reservation.")
		}
		if rb.RevertCommit != "" {
			fmt.Fprintf(&b, " The base branch without its change is commit %s.", code(rb.RevertCommit))
		}
		b.WriteString("\n")
	}
	for _, f := range r.Findings {
		kind := "Note"
		switch {
		case f.Blocking && r.Command == "reconcile" && (f.Code == "STATE_DRIFT" || f.Code == "CONFIG_DRIFT"):
			kind = "Difference" // nothing is blocked: it is what the run found
		case f.Code == "STRICT_MODE" && f.Blocking:
			kind = "Attention" // nor here: a person has to look at it
		case f.Code == "IN_DOUBT" && f.Blocking && r.Command == "land" && r.Result == NeedsAttention:
			// The landing is done. Another transaction of the pull request
			// is QUARANTINED, and that is what there is to look at.
			kind = "Attention"
		case f.Blocking:
			kind = "Blocked"
		}
		fmt.Fprintf(&b, "\n**%s: %s.** %s\n", kind, f.Code, f.Message)
		for _, a := range f.Addresses {
			fmt.Fprintf(&b, "- %s\n", code(a))
		}
		if f.Code == "MERGE_CONFLICT" || f.Code == "UNSUPPORTED" || f.Code == "SETTINGS_IN_REPOSITORY" {
			// The files are named by keys only: a name from the repository
			// is not put into a message (DESIGN.md 13.10).
			for _, k := range f.Keys {
				fmt.Fprintf(&b, "- %s\n", code(strings.TrimPrefix(k.Key, "cfg:file:")))
			}
		}
		for _, c := range f.ConflictsWith {
			held := "held by "
			switch f.Code {
			case "DEPENDENT_TX":
				held = "" // it built on what was written, and may have ended
			case "STALE_BASE":
				held = "" // it has landed, and the base commit is from before
			}
			fmt.Fprintf(&b, "- %stransaction %s (%s)", held, code(c.Tx), code(c.Status))
			if c.PRRef != "" {
				fmt.Fprintf(&b, " of %s", code(c.PRRef))
			}
			b.WriteString("\n")
		}
		if c := f.Cause; c != nil {
			switch c.Kind {
			case "transaction":
				fmt.Fprintf(&b, "- likely cause: transaction %s", code(c.Tx))
				if c.PRRef != "" {
					fmt.Fprintf(&b, " of %s", code(c.PRRef))
				}
				b.WriteString("\n")
			case "outside":
				b.WriteString("- likely cause: a change that no transaction made\n")
			default:
				b.WriteString("- cause not known\n")
			}
		}
		var next []string
		for _, a := range f.NextActions {
			step := strings.ReplaceAll(a.Action, "_", " ")
			if !a.NotBefore.IsZero() {
				// To the second: it is a time to act on, and a minute
				// earlier would be too early.
				step += " (not before " + a.NotBefore.UTC().Format("2006-01-02 15:04:05Z") + ")"
			}
			next = append(next, step)
		}
		if len(next) > 0 {
			fmt.Fprintf(&b, "\nWhat can be done: %s.\n", strings.Join(next, ", or "))
		}
	}
	if r.Query != nil && r.Error == "" {
		r.queried(&b)
	} else if r.Command == "status" && r.Error == "" {
		if len(r.Transactions) == 0 {
			b.WriteString("No transaction holds or waits for a reservation.\n")
		} else {
			b.WriteString("| Transaction | Status | Pull request | By | Since | Writes |\n|---|---|---|---|---|---|\n")
		}
		for _, t := range r.Transactions {
			writes := make([]string, len(t.Writes))
			for i, w := range t.Writes {
				writes[i] = code(w)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", code(t.ID), code(t.Status), code(t.PRRef), code(t.Actor),
				t.Since.UTC().Format("2006-01-02 15:04Z"), strings.Join(writes, ", "))
		}
	}
	if r.Command == "mode" && r.Mode != nil {
		b.WriteString(r.Mode.markdown())
	}
	if t := r.Transaction; t != nil {
		fmt.Fprintf(&b, "\nTransaction %s is %s. Plan digest: %s\n", code(t.ID), code(t.Status), code(t.PlanDigest))
	}
	if r.Transaction != nil && r.HeadSHA != "" && (r.Command == "plan" || r.Command == "apply") {
		// The digest is of this commit: an approval names both.
		fmt.Fprintf(&b, "\nCommit of the change: %s\n", code(r.HeadSHA))
	}
	if len(r.ApplyCommand) > 0 {
		b.WriteString("\nAn approval is of this plan and this commit together. With the other options of the plan, such as `-base` and `-pr`, " +
			"this applies them and nothing else:\n\n" + fenced(shell(r.ApplyCommand)))
	}
	return b.String()
}

// markdown renders the answer of the mode command. Who switched and why is
// text of a person: a code span like every name.
func (m Mode) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nThe mode is %s: %s in the coordinator, %s in the file of the base branch.\n", m.Effective, m.Stored, m.Configured)
	if d := m.Current; d != nil {
		fmt.Fprintf(&b, "\nOf the %d changes that landed since %s and count for the next switch, %d were found to have caused drift.",
			d.Landed, d.From.UTC().Format("2006-01-02 15:04Z"), d.Drifted)
		if d.Missing > 0 {
			fmt.Fprintf(&b, " The history has lost %d positions of the log.", d.Missing)
		}
		b.WriteString("\n")
	}
	if len(m.Changes) > 0 {
		b.WriteString("\n| Switched to | At | By | Why |\n|---|---|---|---|\n")
	}
	for _, c := range m.Changes {
		why := ""
		if c.Reason != "" {
			why = code(c.Reason)
		} else if d := c.Drift; d != nil {
			why = fmt.Sprintf("%d of %d changes caused drift", d.Drifted, d.Landed)
			for i, id := range d.Causes {
				why += map[bool]string{true: ": ", false: ", "}[i == 0] + code(id)
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", c.To, c.At.UTC().Format("2006-01-02 15:04Z"), code(c.Actor), why)
	}
	return b.String()
}
