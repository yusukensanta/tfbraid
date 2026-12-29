package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var reportSchema, _ = filepath.Abs("../../docs/spec/report.schema.json")

// TestStatusByActorAndPullRequest lists from both coordinators, with no right
// to write: the same from each, as JSON that follows the report schema and as
// text.
func TestStatusByActorAndPullRequest(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path, objects := shownLog(t, now)
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schema, err := compiler.Compile(reportSchema)
	if err != nil {
		t.Fatal(err)
	}
	printed := map[string]string{}
	for _, name := range []string{"sqlite", "s3"} {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			t.Chdir(t.TempDir())
			where := "sqlite:" + path
			if name == "s3" {
				readOnlyStore(t, "/log/team/scope/", objects)
				where = "s3://log/team/scope"
			}
			status := func(args ...string) string {
				t.Helper()
				var stdout bytes.Buffer
				var stderr lockedBuffer
				if code := run(context.Background(), append([]string{"status", "-coordinator", where}, args...), &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
					t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
				}
				return stdout.String()
			}
			type listed struct {
				Query struct {
					Actor string
					PRRef string `json:"pr_ref"`
					Since time.Time
				}
				Transactions []struct {
					ID, Status, Actor string
					PRRef             string `json:"pr_ref"`
					HeadSHA           string `json:"head_sha"`
					Roles             []string
					Writes            []string
				}
			}
			parse := func(doc string) (out listed) {
				t.Helper()
				value, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
				if err == nil {
					err = schema.Validate(value)
				}
				if err != nil {
					t.Fatalf("%v\n%s", err, doc)
				}
				if err := json.Unmarshal([]byte(doc), &out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			doc := status("-pr", "o/r#7", "-json")
			got := parse(doc)
			// The newer one is in the registry; the older one only in the
			// history, landed three days ago and within the default 28 days.
			if len(got.Transactions) != 2 || got.Transactions[0].ID != shownNew || got.Transactions[1].ID != shownOld ||
				got.Transactions[1].Status != "LANDED" || got.Transactions[1].HeadSHA != strings.Repeat("a", 40) || got.Transactions[0].Writes != nil ||
				got.Query.PRRef != "o/r#7" || now.Sub(got.Query.Since) < 27*day || now.Sub(got.Query.Since) > 29*day {
				t.Errorf("%s", doc)
			}
			if got := parse(status("-pr", "o/r#7", "-since", "2d", "-json")); len(got.Transactions) != 1 || got.Transactions[0].ID != shownNew {
				t.Errorf("the last two days: %+v", got.Transactions)
			}
			doc = status("-actor", "agent:claude", "-json")
			if got := parse(doc); len(got.Transactions) != 1 || got.Transactions[0].ID != shownOld || strings.Join(got.Transactions[0].Roles, " ") != "started" {
				t.Errorf("%s", doc)
			}
			// The name with line breaks and an escape stays on its line.
			text := status("-pr", "o/r#7")
			if strings.ContainsAny(text, "\r\x1b") || strings.Contains(text, "\ntransaction ") || strings.Count(text, "\n| ") != 3 ||
				!strings.Contains(text, "those that hold or wait for a reservation, and those whose status changed since ") ||
				!strings.Contains(text, "proves nothing") {
				t.Errorf("%q", text)
			}
			if got := status("-actor", "human:nobody"); !strings.Contains(got, "None found.") {
				t.Errorf("%s", got)
			}
			// Without a query status is as it was: nothing that has landed.
			if got := status("-json"); strings.Contains(got, shownOld) || strings.Contains(got, `"query"`) {
				t.Errorf("%s", got)
			}
			// The times of the query differ between the two runs, so they are
			// left out of the comparison.
			for _, line := range strings.Split(status("-pr", "o/r#7"), "\n") {
				if !strings.Contains(line, "status changed since") {
					printed[name] += line + "\n"
				}
			}
		})
	}
	if printed["sqlite"] != printed["s3"] || printed["s3"] == "" {
		t.Errorf("the coordinators list differently:\n%s\n%s", printed["sqlite"], printed["s3"])
	}
}

func TestStatusQueryUsage(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "-help"}, "-actor kind:name"},
		{[]string{"status", "-help"}, "no proof of who ran it"},
		{[]string{"status", "-since", "1d", "-coordinator", "x://y"}, "-since goes with -actor or -pr"},
		{[]string{"status", "-actor", "", "-coordinator", "x://y"}, "-actor is empty"},
		{[]string{"status", "-pr=", "-coordinator", "x://y"}, "-pr is empty"},
		{[]string{"status", "-pr", "", "-actor", "agent:x", "-coordinator", "x://y"}, "-pr is empty"},
		{[]string{"status", "-actor", "claude", "-coordinator", "x://y"}, `-actor "claude": want kind:name`},
		{[]string{"status", "-actor", "bot:claude", "-coordinator", "x://y"}, "want kind:name"},
		{[]string{"status", "-actor", "agent:", "-coordinator", "x://y"}, "want kind:name"},
		{[]string{"recover", "-help"}, "-actor kind:name"},
		{[]string{"recover", "tx1", "-actor", "claude", "-coordinator", "x://y"}, `-actor "claude": want kind:name`},
		{[]string{"land", "tx1", "-actor", "bot:claude", "-coordinator", "x://y"}, `-actor "bot:claude": want kind:name`},
		{[]string{"recover", "tx1", "-actor", "robot:x", "-coordinator", "x://y"}, "want kind:name"},
	} {
		var stdout bytes.Buffer
		var stderr lockedBuffer
		plainEnvironment(t)
		t.Chdir(t.TempDir())
		run(context.Background(), tt.args, &stdout, &stderr)
		if !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%v: %s", tt.args, stderr.String())
		}
	}
}
