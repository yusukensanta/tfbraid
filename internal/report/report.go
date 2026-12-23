// Package report is the output of tfbraid commands: one JSON document that
// follows docs/spec/report.schema.json, and its rendering for a pull request.
package report

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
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
	Writes        []Write      `json:"writes,omitempty"`
	Footprint     []Key        `json:"footprint,omitempty"`
	Findings      []Finding    `json:"findings,omitempty"`
	// Transactions is the answer of the status command.
	Transactions []TxInfo `json:"transactions,omitempty"`
	// Reconciliation is the summary of the reconcile command.
	Reconciliation *Reconciliation `json:"reconciliation,omitempty"`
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
	// Skipped differ, and were left alone because a transaction is in flight.
	Skipped int `json:"skipped"`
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
}

// Marker starts a comment of tfbraid, so that it can be found and replaced.
const Marker = "<!-- tfbraid -->"

// maxRows limits the table of a comment. GitHub refuses very long comments.
const maxRows = 100

// code renders text from the pull request, such as an address, so that it
// cannot act as Markdown or HTML.
func code(s string) string {
	s = strings.NewReplacer("`", "'", "|", "¦", "\n", " ", "\r", " ").Replace(s)
	return "`" + s + "`"
}

// Markdown renders the report as a comment for a pull request.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### tfbraid %s: %s\n\n", Marker, r.Command, strings.ReplaceAll(r.Result, "_", " "))
	if r.Error != "" {
		fmt.Fprintf(&b, "```\n%s\n```\n", strings.ReplaceAll(r.Error, "```", "'''"))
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
	switch {
	case len(summary) > 0:
		fmt.Fprintf(&b, "%s.\n\n| Action | Resource | Changes | Why | Rollback |\n|---|---|---|---|---|\n", strings.Join(summary, ", "))
	case r.Result == OK && (r.Command == "plan" || r.Command == "apply"):
		b.WriteString("No changes to apply.\n")
	}
	if rc := r.Reconciliation; rc != nil {
		fmt.Fprintf(&b, "Compared %d resources at log position %d: %d were not in the state as they really are (%d repaired), "+
			"%d differ from the configuration, %d were left alone because a transaction is in flight.\n",
			rc.Checked, rc.Seq, rc.Drifted, rc.Repaired, rc.ConfigDifferences, rc.Skipped)
		if rc.DryRun {
			b.WriteString("\nDry run: nothing was changed or recorded.\n")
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
	for _, f := range r.Findings {
		kind := "Note"
		switch {
		case f.Blocking && r.Command == "reconcile":
			kind = "Difference" // nothing is blocked: it is what the run found
		case f.Blocking:
			kind = "Blocked"
		}
		fmt.Fprintf(&b, "\n**%s: %s.** %s\n", kind, f.Code, f.Message)
		for _, a := range f.Addresses {
			fmt.Fprintf(&b, "- %s\n", code(a))
		}
		for _, c := range f.ConflictsWith {
			fmt.Fprintf(&b, "- held by transaction %s (%s)", code(c.Tx), c.Status)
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
			next = append(next, strings.ReplaceAll(a.Action, "_", " "))
		}
		if len(next) > 0 {
			fmt.Fprintf(&b, "\nWhat can be done: %s.\n", strings.Join(next, ", or "))
		}
	}
	if r.Command == "status" && r.Error == "" {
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
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", code(t.ID), t.Status, code(t.PRRef), code(t.Actor),
				t.Since.UTC().Format("2006-01-02 15:04Z"), strings.Join(writes, ", "))
		}
	}
	if t := r.Transaction; t != nil {
		fmt.Fprintf(&b, "\nTransaction %s is %s. Plan digest: %s\n", code(t.ID), t.Status, code(t.PlanDigest))
	}
	return b.String()
}
