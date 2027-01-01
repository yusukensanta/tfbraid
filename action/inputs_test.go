//go:build !windows

package action

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// inputRow is one line of action/inputs.txt: an input of the action, its
// default, and the commands that use it.
type inputRow struct {
	name, variable, def string
	commands            []string
	// forAll says that every command uses it, so that the first step need not
	// have it.
	forAll bool
}

// inputsTable is the table that inputs.sh reads, read as the script reads it:
// words with space between them.
func inputsTable(t *testing.T) []inputRow {
	t.Helper()
	data, err := os.ReadFile("inputs.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(data), "\n") || strings.Contains(string(data), "\r") {
		t.Fatal("inputs.txt has to end with a line feed, and has no carriage return")
	}
	var rows []inputRow
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || line != strings.TrimSpace(line) || strings.ContainsAny(line, "\t\\") {
			t.Fatalf("inputs.txt: the line %q is not an input, a default, and commands", line)
		}
		row := inputRow{name: fields[0], def: fields[1], commands: fields[2:]}
		if row.def == "-" {
			row.def = ""
		}
		row.variable = "INPUT_" + strings.ReplaceAll(strings.ToUpper(row.name), "-", "_")
		rows = append(rows, row)
	}
	if len(rows) == 0 || rows[0].name != "command" {
		t.Fatal("inputs.txt: the first line is that of command, with every command")
	}
	for i := range rows {
		rows[i].forAll = len(rows[i].commands) == len(rows[0].commands)
	}
	return rows
}

// The table has every input of action.yml, with its default, and nothing
// else; its commands are those of the action, each once.
func TestInputsTableIsThatOfTheAction(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Inputs map[string]struct {
			Default     *string
			Description string
		}
	}
	if err := yaml.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	rows := inputsTable(t)
	all := rows[0].commands
	if want := []string{"plan", "apply", "land", "status", "reconcile", "export", "recover", "rollback", "comment", "approval", "merge"}; !slices.Equal(all, want) {
		t.Errorf("the commands of the table are %v, want %v", all, want)
	}
	// The commands as the description of the input names them.
	if list, _, _ := strings.Cut(action.Inputs["command"].Description, "."); list != strings.Join(all[:len(all)-1], ", ")+", or "+all[len(all)-1] {
		t.Errorf("action.yml names the commands %q, and the table %v", list, all)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if seen[row.name] {
			t.Errorf("the table has %s twice", row.name)
		}
		seen[row.name] = true
		input, ok := action.Inputs[row.name]
		if !ok {
			t.Errorf("the table has %s, which is no input of action.yml", row.name)
			continue
		}
		def := ""
		if input.Default != nil {
			def = *input.Default
		}
		if def != row.def {
			t.Errorf("the default of %s is %q in action.yml and %q in the table", row.name, def, row.def)
		}
		// "-" stands for no default, and the script compares without the
		// space around a value.
		if def == "-" || def != strings.TrimSpace(def) || strings.ContainsAny(def, " \t\n") {
			t.Errorf("the default %q of %s cannot be written in the table", def, row.name)
		}
		for i, command := range row.commands {
			if !slices.Contains(all, command) || slices.Contains(row.commands[:i], command) {
				t.Errorf("%s: the command %q is not one of the action, or is there twice", row.name, command)
			}
		}
		if !strings.HasPrefix(strings.ToLower(row.name), row.name) || strings.Trim(row.name, "abcdefghijklmnopqrstuvwxyz-") != "" {
			t.Errorf("the name %q is not of small letters and hyphens, which is what the script makes a variable of", row.name)
		}
	}
	for name := range action.Inputs {
		if !seen[name] {
			t.Errorf("action.yml has the input %s, and the table action/inputs.txt does not say which command uses it", name)
		}
	}
	// The token is never in the first step: every command uses it.
	for _, row := range rows {
		if (row.name == "command" || row.name == "github-token") && !row.forAll {
			t.Errorf("%s is not for every command", row.name)
		}
	}
}

// given is a value for an input that is none of its defaults and that nothing
// else in what the script prints has.
const given = "sEcReT-of-a-pull-request"

// An input that the command does not use gives a warning, as an annotation
// and as a line of the log, with the input and the command and without what
// was given; one that it uses gives none. The run goes on.
func TestInputsWarnAboutWhatACommandDoesNotUse(t *testing.T) {
	t.Parallel()
	rows := inputsTable(t)
	// One subtest for each command, at once: each row starts the script on its
	// own, so that each warning is seen alone.
	for _, command := range rows[0].commands {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			for _, row := range rows {
				if row.forAll || notForAll[row.variable] != "" {
					continue // refused, or used: TestInputsAreRefusedWithAnotherCommand
				}
				for _, value := range []string{given, " \n" + given + "\n"} {
					a := newInputs(t, command)
					a.env[row.variable] = value
					out, code := a.run()
					want := ""
					if command == "reconcile" && row.name == "actor" {
						// Used with apply-base only, which this step does not set:
						// TestInputsWarnAboutAnActorThatReconcileDoesNotRecord.
						want = "::warning title=tfbraid::the command reconcile does not use the input actor without apply-base, and nothing was done with it: " +
							"take it out of the step, or set apply-base to \"true\"\n" +
							"tfbraid: warning: the command reconcile does not use the input actor without apply-base\n"
					}
					if !slices.Contains(row.commands, command) {
						want = "::warning title=tfbraid::the command " + command + " does not use the input " + row.name +
							", and nothing was done with it: take it out of the step. A later version of tfbraid refuses it\n" +
							"tfbraid: warning: the command " + command + " does not use the input " + row.name + "\n"
					}
					if code != 0 || out != want {
						t.Errorf("%s with %s: exit %d\n%s\nwant\n%s", command, row.name, code, out, want)
					}
				}
			}
		})
	}
}

// Each input has a warning of its own, in the order of the table, and none of
// them has a value.
func TestInputsWarnAboutEachInput(t *testing.T) {
	t.Parallel()
	a := newInputs(t, "status")
	for _, row := range inputsTable(t) {
		if !row.forAll && notForAll[row.variable] == "" {
			a.env[row.variable] = given + "\n::error::" + row.name
		}
	}
	out, code := a.run()
	var names []string
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if name, found := strings.CutPrefix(line, "tfbraid: warning: the command status does not use the input "); found {
			names = append(names, name)
		} else if !strings.HasPrefix(line, "::warning title=tfbraid::the command status does not use the input ") {
			t.Errorf("the line %q", line)
		}
	}
	want := []string{"base", "head", "pr", "digest", "auto-approve", "wait", "actor", "tx", "apply-base", "skip-outputs", "unfinished", "unmerged", "engine", "inputs",
		"comment", "comment-author", "about", "report-file", "comment-file", "environment", "self-approval", "merge-method", "plan-workflow", "approval-comment"}
	if code != 0 || !slices.Equal(names, want) || strings.Contains(out, given) || strings.Contains(out, "::error") {
		t.Errorf("exit %d, warnings about %v, want %v\n%s", code, names, want, out)
	}
}

// What is not given gives no warning: nothing, white space, and the default,
// also where the default is not empty. Another value than the default does,
// also one that turns the input off.
func TestInputsWarnAboutWhatDiffersFromTheDefault(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		command, variable, value string
		warns                    bool
	}{
		"the default":                        {"status", "INPUT_COMMENT", "true", false},
		"the default with space":             {"status", "INPUT_COMMENT", " true\n", false},
		"off, where the default is on":       {"status", "INPUT_COMMENT", "false", true},
		"false, the default":                 {"plan", "INPUT_AUTO_APPROVE", "false", false},
		"true":                               {"plan", "INPUT_AUTO_APPROVE", "true", true},
		"another spelling than the default":  {"plan", "INPUT_AUTO_APPROVE", "False", true},
		"nothing, where there is a default":  {"plan", "INPUT_AUTO_APPROVE", "", false},
		"space, where there is a default":    {"approval", "INPUT_WORKING_DIRECTORY", " \n\t", false},
		"the directory of the default":       {"approval", "INPUT_WORKING_DIRECTORY", ".", false},
		"another directory":                  {"approval", "INPUT_WORKING_DIRECTORY", "infra", true},
		"the author of the default":          {"reconcile", "INPUT_COMMENT_AUTHOR", "github-actions[bot]", false},
		"another author":                     {"reconcile", "INPUT_COMMENT_AUTHOR", "someone", true},
		"the command of the default":         {"merge", "INPUT_ABOUT", "plan", false},
		"another command":                    {"merge", "INPUT_ABOUT", "apply", true},
		"a digest for a plan":                {"plan", "INPUT_DIGEST", approvedDigest, true},
		"a digest for an apply":              {"apply", "INPUT_DIGEST", approvedDigest, false},
		"a value like a pattern":             {"plan", "INPUT_WAIT", "*", true},
		"a value like an option of the test": {"plan", "INPUT_WAIT", "-n", true},
	} {
		a := newInputs(t, c.command)
		a.env[c.variable] = c.value
		out, code := a.run()
		if code != 0 || (out != "") != c.warns || strings.Count(out, "\n") > 2 {
			t.Errorf("%s: exit %d, want a warning: %v\n%s", name, code, c.warns, out)
		}
	}
}

// A command that the action does not have is refused by the step that would
// run it, and nothing is said about its inputs here: its name would be text
// of the workflow in an annotation.
func TestInputsWarnAboutNoUnknownCommand(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"", "Plan", "plan ", "plan apply", "*", "show", "Rollback", "Recover", "plan\n::error::x", "command"} {
		a := newInputs(t, command)
		a.env["INPUT_DIGEST"], a.env["INPUT_WAIT"] = approvedDigest, "15m"
		if out, code := a.run(); code != 0 || out != "" {
			t.Errorf("%q: exit %d\n%s", command, code, out)
		}
	}
}

// Without its table the step does not go on as if nothing were unused, and
// without what the scripts share it does not begin.
func TestInputsNeedTheTable(t *testing.T) {
	t.Parallel()
	for missing, others := range map[string][]string{"inputs.txt": {"inputs.sh", "shared.sh"}, "shared.sh": {"inputs.sh", "inputs.txt"}} {
		a := newInputs(t, "plan")
		dir := t.TempDir()
		for _, name := range others {
			content, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), content, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		a.script = filepath.Join(dir, "inputs.sh")
		if out, code := a.run(); code != 1 || !strings.HasPrefix(out, "::error title=tfbraid::the action is not complete: action/"+missing+" is missing") {
			t.Errorf("without %s: exit %d\n%s", missing, code, out)
		}
	}
}

// usesOfTheAction are the steps below a node that use this action, as the
// inputs that each gives.
func usesOfTheAction(node *yaml.Node, found *[]map[string]string) {
	if node.Kind == yaml.MappingNode {
		var uses string
		var with map[string]string
		for i := 0; i+1 < len(node.Content); i += 2 {
			switch node.Content[i].Value {
			case "uses":
				uses = node.Content[i+1].Value
			case "with":
				with = map[string]string{}
				for j := 0; j+1 < len(node.Content[i+1].Content); j += 2 {
					with[node.Content[i+1].Content[j].Value] = node.Content[i+1].Content[j+1].Value
				}
			}
		}
		if strings.HasPrefix(uses, "yusukensanta/tfbraid@") || uses == "./" || uses == "." {
			*found = append(*found, with)
		}
	}
	for _, child := range node.Content {
		usesOfTheAction(child, found)
	}
}

// The workflows of this repository and the examples of docs/usage.md and its pages give a
// command only inputs that it uses: none of them would get the warning.
func TestExamplesGiveNoInputThatIsNotUsed(t *testing.T) {
	t.Parallel()
	rows := inputsTable(t)
	texts := map[string]string{}
	files, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		texts[filepath.Base(file)] = string(data)
	}
	yamlBlocks := 0
	for _, name := range usagePages(t) {
		blocks := strings.Split(readPage(t, name), "\n```yaml\n")
		for i, block := range blocks[1:] {
			text, _, closed := strings.Cut(block, "\n```\n")
			if !closed {
				t.Fatalf("%s: the block %d of YAML does not end", name, i+1)
			}
			texts[name+", block "+strings.SplitN(text, "\n", 2)[0]] = text
			yamlBlocks++
		}
	}
	// As many as docs/usage.md had as one page, the workflow that recovers,
	// the one that rolls back, the step that pushes the commit of a rollback,
	// the workflow that lands a rollback, and for the merge after an approval
	// by a comment the line of the comment's step and the workflow.
	if yamlBlocks != 30 {
		t.Errorf("the pages have %d blocks of YAML, and 30 are known", yamlBlocks)
	}
	steps := 0
	for name, text := range texts {
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
			if strings.HasPrefix(name, "docs/") {
				continue // a part of a file, with words about what is left out
			}
			t.Fatalf("%s: %v", name, err)
		}
		var found []map[string]string
		usesOfTheAction(&doc, &found)
		for _, with := range found {
			steps++
			command := with["command"]
			if !slices.Contains(rows[0].commands, command) {
				t.Errorf("%s: a step with the command %q", name, command)
				continue
			}
			for _, row := range rows {
				// What is refused is not ignored, and verify.yml tries that.
				if _, gives := with[row.name]; gives && !slices.Contains(row.commands, command) && notForAll[row.variable] == "" {
					t.Errorf("%s: a step gives %s to the command %s, which does not use it", name, row.name, command)
				}
				delete(with, row.name)
			}
			for input := range with {
				t.Errorf("%s: a step gives %s, which is no input", name, input)
			}
		}
	}
	if steps < 20 {
		t.Errorf("found %d steps that use the action, which is fewer than there are", steps)
	}
}

// The table of inputs in docs/usage/github-actions.md names, for each input,
// the commands that inputs.txt has for it, and no other. A row of the page is
// an input or several in code spans, then what it is for, then the meaning.
// What it is for is a list with commas, and each entry begins with a command
// or is "all"; what follows the command, such as "with `digest`", narrows it
// and is not compared.
func TestInputsOfTheGuideAreThoseOfTheTable(t *testing.T) {
	t.Parallel()
	rows := inputsTable(t)
	all := rows[0].commands
	data, err := os.ReadFile(filepath.Join("..", "docs", "usage", "github-actions.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(data), "\n| Input | For | Meaning |\n|---|---|---|\n")
	if !found {
		t.Fatal("docs/usage/github-actions.md has no table that begins with | Input | For | Meaning |")
	}
	guide := map[string][]string{}
	for _, line := range strings.Split(table, "\n") {
		if !strings.HasPrefix(line, "|") {
			break
		}
		cells := strings.SplitN(strings.TrimPrefix(line, "|"), "|", 3)
		if len(cells) != 3 {
			t.Fatalf("the row %q has no three cells", line)
		}
		// The names: every other piece between backticks, and commas between.
		pieces := strings.Split(strings.TrimSpace(cells[0]), "`")
		var names []string
		for i, piece := range pieces {
			switch {
			case i%2 == 1:
				names = append(names, piece)
			case i == 0 && piece != "", i == len(pieces)-1 && piece != "", i > 0 && i < len(pieces)-1 && piece != ", ":
				t.Fatalf("the row %q: its first cell is not inputs in code spans with commas between", line)
			}
		}
		if len(names) == 0 || len(pieces)%2 == 0 {
			t.Fatalf("the row %q names no input", line)
		}
		var commands []string
		for _, entry := range strings.Split(cells[1], ",") {
			words := strings.Fields(entry)
			switch {
			case len(words) == 1 && words[0] == "all":
				commands = append(commands, all...)
			case len(words) > 0 && slices.Contains(all, words[0]):
				commands = append(commands, words[0])
			default:
				t.Fatalf("the row %q: %q does not begin with a command of the action", line, entry)
			}
		}
		for _, name := range names {
			guide[name] = append(guide[name], commands...)
		}
	}
	for _, row := range rows {
		for _, command := range all {
			inGuide, inTable := slices.Contains(guide[row.name], command), slices.Contains(row.commands, command)
			if inGuide && !inTable {
				t.Errorf("the guide says that %s is for %s, and action/inputs.txt does not", row.name, command)
			}
			if inTable && !inGuide {
				t.Errorf("action/inputs.txt says that %s is for %s, and no row of the guide does", row.name, command)
			}
		}
		delete(guide, row.name)
	}
	for name := range guide {
		t.Errorf("the guide has a row for %s, which is no input of action/inputs.txt", name)
	}
}

// The table says that reconcile uses actor, and it does only with apply-base:
// without, run.sh passes no actor on, and nothing records who asked. The
// action warns, as for an input that the command does not use, and goes on.
// With apply-base, and for every other command that records who ran it,
// nothing is said.
func TestInputsWarnAboutAnActorThatReconcileDoesNotRecord(t *testing.T) {
	t.Parallel()
	const warning = "::warning title=tfbraid::the command reconcile does not use the input actor without apply-base, and nothing was done with it: " +
		"take it out of the step, or set apply-base to \"true\"\n" +
		"tfbraid: warning: the command reconcile does not use the input actor without apply-base\n"
	for name, tt := range map[string]struct {
		command, actor, applies string
		warns                   bool
	}{
		"reconcile":                       {"reconcile", "agent:" + given, "false", true},
		"reconcile, apply-base not given": {"reconcile", "agent:" + given, "", true},
		"reconcile, apply-base in a way that run.sh does not take": {"reconcile", "agent:" + given, "True", true},
		"reconcile with apply-base":                                {"reconcile", "agent:" + given, "true", false},
		"reconcile without an actor":                               {"reconcile", "", "false", false},
		"reconcile with white space for one":                       {"reconcile", " \n", "false", false},
		"apply":                                                    {"apply", "agent:" + given, "false", false},
		"land":                                                     {"land", "agent:" + given, "false", false},
		"recover":                                                  {"recover", "agent:" + given, "false", false},
		"rollback":                                                 {"rollback", "agent:" + given, "false", false},
	} {
		a := newInputs(t, tt.command)
		a.env["INPUT_ACTOR"], a.env["INPUT_APPLY_BASE"] = tt.actor, tt.applies
		out, code := a.run()
		want := ""
		if tt.warns {
			want = warning
		}
		if code != 0 || out != want || strings.Contains(out, given) {
			t.Errorf("%s: exit %d\n%s\nwant\n%s", name, code, out, want)
		}
		// What the script that runs tfbraid does is what the warning says.
		if tt.command != "reconcile" {
			continue
		}
		b := newAction(t, "reconcile")
		b.env["INPUT_ACTOR"], b.env["INPUT_APPLY_BASE"], b.env["INPUT_BASE"] = tt.actor, tt.applies, ""
		if _, code := b.run(); code != 0 || strings.Contains(b.read("args"), " -actor ") == tt.warns && tt.actor != "" && strings.TrimSpace(tt.actor) != "" {
			t.Errorf("%s: run.sh, exit %d, arguments %q: the warning says that the actor is not passed on: %t", name, code, b.read("args"), tt.warns)
		}
	}
}
