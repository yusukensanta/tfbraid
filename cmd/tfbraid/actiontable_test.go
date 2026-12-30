package main

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The page of the action has a table of what the command line takes and no
// input of the action reaches. It is held against the two lists that decide:
// the options of each command, as its help prints them, and action/inputs.txt,
// which says which command uses which input. An option that is new, or an
// input that is, fails here until the table says so.
func TestTheTableOfWhatTheActionLeavesOut(t *testing.T) {
	// The inputs whose option has another name. Every other input that is an
	// option has the name of the option.
	option := map[string]string{"working-directory": "dir", "inputs": "input", "apply-base": "apply"}
	// What the action sets by itself for every command: the two files of the
	// report.
	always := []string{"json", "markdown"}

	list, err := os.ReadFile("../../action/inputs.txt")
	if err != nil {
		t.Fatal(err)
	}
	passed := map[string][]string{} // by command, the options that an input sets
	for _, line := range strings.Split(string(list), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.HasPrefix(line, "#") {
			continue
		}
		name := fields[0]
		if other, ok := option[name]; ok {
			name = other
		}
		for _, command := range fields[2:] {
			passed[command] = append(passed[command], name)
		}
	}

	page, err := os.ReadFile("../../docs/usage/github-actions.md")
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(page), "| Command | Not in the action | Instead |\n|---|---|---|\n")
	if !found {
		t.Fatal("docs/usage/github-actions.md has no table of what the action leaves out")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	said := map[string][]string{}
	for _, row := range strings.Split(table, "\n") {
		cells := strings.Split(row, "|")
		if len(cells) < 4 {
			t.Fatalf("a row of the table is not whole: %s", row)
		}
		var options []string
		for _, m := range regexp.MustCompile("`-([a-z-]+)`").FindAllStringSubmatch(cells[2], -1) {
			options = append(options, m[1])
		}
		for _, command := range strings.Split(cells[1], ",") {
			said[strings.TrimSpace(command)] = options
		}
	}

	flagLine := regexp.MustCompile(`(?m)^  -([a-z-]+)`)
	without := map[string][]string{} // by option of always, the commands that do not have it
	for _, command := range []string{"plan", "apply", "land", "status", "reconcile", "export", "recover", "rollback"} {
		var out bytes.Buffer
		var help lockedBuffer
		if code := run(context.Background(), []string{command, "-help"}, &out, &help); code != exitOK {
			t.Fatalf("%s -help: exit code %d", command, code)
		}
		var left, has []string
		for _, m := range flagLine.FindAllStringSubmatch(help.String(), -1) {
			has = append(has, m[1])
			if !slices.Contains(passed[command], m[1]) && !slices.Contains(always, m[1]) {
				left = append(left, m[1])
			}
		}
		for _, name := range always {
			if !slices.Contains(has, name) {
				without[name] = append(without[name], command)
			}
		}
		if len(left) == 0 && len(passed[command]) == 0 {
			t.Fatalf("%s: neither the help nor action/inputs.txt was read", command)
		}
		got, ok := said[command]
		if !ok {
			t.Errorf("the table has no row for %s", command)
			continue
		}
		slices.Sort(left)
		got = slices.Clone(got)
		slices.Sort(got)
		if !slices.Equal(got, left) {
			t.Errorf("%s: the table says that the action leaves out %v, and by the help and action/inputs.txt it is %v", command, got, left)
		}
	}
	// The sentence below the table says which of these commands have the two
	// options that the action sets itself. It is written from the help here,
	// and the page has to have it in these words.
	part := func(name string) string {
		if missing := without[name]; len(missing) > 0 {
			return " but " + strings.Join(missing, ", ") + " has `-" + name + "`"
		}
		return " has `-" + name + "`"
	}
	sentence := "Every command that the action runs has `-json` and `-markdown`"
	if len(without["json"])+len(without["markdown"]) > 0 {
		sentence = "Every command that the action runs" + part("json") + ", and every one" + part("markdown")
	}
	sentence += ", which the action sets itself"
	if !strings.Contains(strings.Join(strings.Fields(string(page)), " "), sentence) {
		t.Errorf("docs/usage/github-actions.md does not say below the table what the help of the commands says:\n%s", sentence)
	}
	// The commands that the action does not have at all.
	for _, command := range []string{"mode", "show", "version"} {
		if _, ok := said[command]; !ok || len(passed[command]) != 0 {
			t.Errorf("%s: the table has no row for it, or action/inputs.txt has it as a command of the action", command)
		}
	}
}
