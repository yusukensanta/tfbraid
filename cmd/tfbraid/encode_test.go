package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// unwritable is a report that is blocked and cannot be written as JSON: an
// action has a time with a year of five digits.
func unwritable() report.Report {
	rep := report.New("apply", time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC))
	rep.Result = report.Blocked
	rep.Transaction = &report.Transaction{ID: "01TX"}
	rep.Findings = []report.Finding{{
		Code: "RESERVED_BY_OTHER", Blocking: true, Message: "held",
		NextActions: []report.Action{{Action: "wait", AfterTx: []string{"01HOLDER"}, NotBefore: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}},
	}}
	return rep
}

// A report that cannot be written as JSON is an error of the command, with
// an error report and exit code 1: nothing on standard output beside the exit
// code of the result would look like a result without a report, which a step
// that reads the report takes for a plan with nothing in the way.
func TestReportThatCannotBeEncoded(t *testing.T) {
	if _, err := json.Marshal(unwritable()); err == nil {
		t.Fatal("the report of this test can be written")
	}
	var stdout, stderr bytes.Buffer
	comment := filepath.Join(t.TempDir(), "comment.md")
	c := newCommand("apply", "apply", &stdout, &stderr)
	code := c.run(t.Context(), []string{"-json", "-markdown", comment}, 0, func([]string) (report.Report, error) { return unwritable(), nil })
	if code != exitError {
		t.Errorf("exit code %d, want %d", code, exitError)
	}
	var got report.Report
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("standard output is no report: %v\n%q", err, stdout.String())
	}
	if got.Result != report.Error || got.Command != "apply" || got.Transaction == nil || got.Transaction.ID != "01TX" || len(got.Findings) != 0 ||
		!strings.Contains(got.Error, "could not be written as JSON") {
		t.Errorf("%+v", got)
	}
	if !strings.Contains(stderr.String(), "tfbraid apply: the report cannot be written as JSON: ") {
		t.Errorf("%s", stderr.String())
	}
	// The comment is of the same report, and not of the one that was lost.
	md, err := os.ReadFile(comment)
	if err != nil || !strings.Contains(string(md), "could not be written as JSON") || strings.Contains(string(md), "RESERVED_BY_OTHER") {
		t.Errorf("%v\n%s", err, md)
	}

	// With an error of the command beside it, the answer is the same.
	stdout.Reset()
	c = newCommand("apply", "apply", &stdout, &stderr)
	code = c.run(t.Context(), []string{"-json"}, 0, func([]string) (report.Report, error) { return unwritable(), errors.New("it failed") })
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || code != exitError || got.Result != report.Error {
		t.Errorf("exit code %d, %v\n%s", code, err, stdout.String())
	}

	// Without -json nothing is encoded, and the report is shown as it is.
	stdout.Reset()
	c = newCommand("apply", "apply", &stdout, &stderr)
	if code := c.run(t.Context(), nil, 0, func([]string) (report.Report, error) { return unwritable(), nil }); code != 3 || stdout.Len() == 0 {
		t.Errorf("exit code %d\n%s", code, stdout.String())
	}
}

// refuses is a standard output that takes nothing.
type refuses struct{}

func (refuses) Write([]byte) (int, error) { return 0, errors.New("closed") }

// A report that standard output does not take is an error, too.
func TestReportThatCannotBeWritten(t *testing.T) {
	var stderr bytes.Buffer
	c := newCommand("plan", "plan", refuses{}, &stderr)
	rep := unwritable()
	rep.Findings = nil
	code := c.run(t.Context(), []string{"-json"}, 0, func([]string) (report.Report, error) { return rep, nil })
	if code != exitError || !strings.Contains(stderr.String(), "tfbraid plan: write the report: closed") {
		t.Errorf("exit code %d\n%s", code, stderr.String())
	}
}
