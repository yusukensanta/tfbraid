//go:build !windows

package action

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const someTransaction = "01KD4M2Y1F5G8H0J3K6M9P2R4S"

// ended returns the lines of the log that say how the command ended.
func ended(out string) (lines []string) {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, ": ended with exit code ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// The log of a step says how it ended, for every command, also where it is
// green: the summary cannot be read through the API.
func TestRunSaysHowItEnded(t *testing.T) {
	t.Parallel()
	counts := `"reconciliation": {"seq": 7, "checked": 12, "drifted": 3, "repaired": 2, "config_differences": 1, "applied": 0, "skipped": 4}`
	transaction := func(status string) string {
		return `"transaction": {"id": "` + someTransaction + `", "status": "` + status + `"}`
	}
	for name, c := range map[string]struct {
		command, fields string
		result          string
		code            int
		want            string
	}{
		"plan":            {"plan", transaction("PLANNED"), "ok", 0, "result ok, transaction " + someTransaction + " PLANNED"},
		"plan, blocked":   {"plan", transaction("PLANNED"), "blocked", 3, "result blocked, transaction " + someTransaction + " PLANNED"},
		"plan, failed":    {"plan", `"error": "head: tofu plan"`, "error", 1, "result error"},
		"apply":           {"apply", transaction("COMMITTED"), "ok", 0, "result ok, transaction " + someTransaction + " COMMITTED"},
		"apply, partial":  {"apply", transaction("PARTIAL"), "needs_attention", 4, "result needs_attention, transaction " + someTransaction + " PARTIAL"},
		"land":            {"land", transaction("LANDED"), "ok", 0, "result ok, transaction " + someTransaction + " LANDED"},
		"status":          {"status", `"transactions": []`, "ok", 0, "result ok"},
		"reconcile":       {"reconcile", counts, "ok", 0, "result ok, checked 12, drifted 3, repaired 2, config_differences 1, applied 0, skipped 4"},
		"a count missing": {"reconcile", `"reconciliation": {"checked": 12}`, "needs_attention", 4, "result needs_attention, checked 12"},
		"unsupported":     {"apply", `"findings": []`, "unsupported", 5, "result unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAction(t, c.command)
			a.env["INPUT_AUTO_APPROVE"] = map[bool]string{true: "true", false: "false"}[c.command == "apply"]
			a.stub(c.code)
			a.report(`{"schema_version": "1", "command": "` + c.command + `", "result": "` + c.result + `", ` + c.fields + `}`)
			out, _ := a.run()
			want := "tfbraid " + c.command + ": ended with exit code " + string(rune('0'+c.code)) + ", " + c.want
			if got := ended(out); !slices.Equal(got, []string{want}) {
				t.Errorf("the log says %q, want %q\n%s", got, want, out)
			}
		})
	}
	a := newAction(t, "export")
	a.stub(1)
	a.report("")
	if out, _ := a.run(); !slices.Equal(ended(out), []string{"tfbraid export: ended with exit code 1, result error"}) {
		t.Errorf("a failed export:\n%s", out)
	}
}

// Code of a change can write the report. Nothing of its own wording gets into
// the line, which the runner reads for commands.
func TestRunSaysNothingThatAReportWorded(t *testing.T) {
	t.Parallel()
	const worded = "worded"
	values := []any{
		worded, "all_" + worded, "ok\n::error::" + worded, "::warning::" + worded, "LANDED\n::error::" + worded, someTransaction + "\n" + worded,
		"12\n::error::" + worded, "$(echo " + worded + ")", []any{worded}, map[string]any{worded: worded}, -1, 1.5, 1e300, true, nil,
	}
	for _, value := range values {
		a := newAction(t, "reconcile")
		counts := map[string]any{}
		for _, name := range []string{"checked", "drifted", "repaired", "config_differences", "applied", "skipped", worded} {
			counts[name] = value
		}
		doc, err := json.Marshal(map[string]any{
			"schema_version": "1", "command": "reconcile", "result": value, "error": worded, "reconciliation": counts,
			"transaction": map[string]any{"id": value, "status": value, "pr_ref": worded},
		})
		if err != nil {
			t.Fatal(err)
		}
		a.report(string(doc))
		out, _ := a.run()
		got := ended(out)
		if len(got) != 1 || strings.Contains(out, worded) || strings.Contains(out, "::error::") {
			t.Errorf("%v: the log:\n%s", value, out)
			continue
		}
		rest := strings.TrimPrefix(got[0], "tfbraid reconcile: ended with exit code 0, result ")
		if rest != "error" && rest != "not known" {
			t.Errorf("%v: the line is %q", value, got[0])
		}
	}
	for _, doc := range []string{"", "no JSON", "[]", `{"result": "ok"} {"result": "` + worded + `"}`} {
		a := newAction(t, "land")
		a.report(doc)
		if out, _ := a.run(); len(ended(out)) != 1 || strings.Contains(out, worded) {
			t.Errorf("%q: the log:\n%s", doc, out)
		}
	}
	// An ID that is good, with a status that is none.
	a := newAction(t, "land")
	a.report(`{"result": "ok", "transaction": {"id": "` + someTransaction + `", "status": "` + worded + `"}}`)
	if out, _ := a.run(); !slices.Equal(ended(out), []string{"tfbraid land: ended with exit code 0, result ok, transaction " + someTransaction}) {
		t.Errorf("the log:\n%s", out)
	}
}

// The words that the script knows are those of the schema of the report.
func TestRunKnowsTheWordsOfTheSchema(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "docs", "spec", "report.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct{ Result struct{ Enum []string } }
		Defs       struct{ Status struct{ Enum []string } } `json:"$defs"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, words := range [][]string{schema.Properties.Result.Enum, schema.Defs.Status.Enum} {
		if len(words) == 0 || !strings.Contains(string(script), "    "+strings.Join(words, " | ")+")") && !strings.Contains(string(script), "  "+strings.Join(words, " | ")+")") {
			t.Errorf("run.sh does not have the list %v", words)
		}
	}
}
