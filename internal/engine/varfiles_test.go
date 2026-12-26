package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestVarFiles(t *testing.T) {
	each := func(options string) []string {
		return []string{"TF_CLI_ARGS_plan=" + options, "TF_CLI_ARGS_apply=" + options, "TF_CLI_ARGS_import=" + options}
	}
	for _, tt := range []struct {
		env   []string
		files []string
		vars  []string
		all   bool
	}{
		{[]string{"HOME=/root", "MY_TF_CLI_ARGS=-var-file=x", "TF_CLI_ARGS_plan=-no-color"}, nil, nil, true},
		{each("-no-color -var-file=envs/a.tfvars --var-file b.tfvars"), []string{"envs/a.tfvars", "b.tfvars"}, nil, true},
		{each("-var-file=g -var-file=s -var-file=g"), []string{"s", "g"}, nil, true},
		{append(each("-var-file=a"), "TF_CLI_ARGS_destroy=-var-file=b", "TF_CLI_ARGS_console=-var-file=b"), []string{"a"}, nil, true},
		// What only the plan is given, the others get as well.
		{each("-var-file=a")[:1], []string{"a"}, nil, true},
		{[]string{"TF_CLI_ARGS_plan=-var-file=a", "TF_CLI_ARGS_import=-var-file=a"}, []string{"a"}, nil, true},
		{each("-var-file=a")[:2], []string{"a"}, nil, true},
		// They contradict each other.
		{each("-var-file=a")[1:], nil, nil, false},
		{append(each("-var-file=a")[:2], "TF_CLI_ARGS_import=-var-file=b"), nil, nil, false},
		{append(each("-var-file=a -var-file=b")[:2], "TF_CLI_ARGS_import=-var-file=b -var-file=a"), nil, nil, false},
		{each("-var r=us -var-file=a"), []string{"a"}, []string{"r"}, true},
		{each("-var=r=us=x"), nil, []string{"r"}, true},
		{each("-var 'r=us' -var='s=a b'"), nil, []string{"r", "s"}, true},
		{each("-var-file='a b'"), []string{"a b"}, nil, true},
		{each(`-var-file=a\ b`), []string{"a b"}, nil, true},
		{each("-var-file"), nil, nil, false},
		{each("-var-file="), []string{""}, nil, false},
		{each("-var-file='a"), nil, nil, false},
		{[]string{"TF_CLI_ARGS=-var-file=a"}, nil, nil, false},
		// Of a variable that is there twice, the last one is the engine's.
		{[]string{"TF_CLI_ARGS_plan=-var-file=a", "TF_CLI_ARGS_plan=-var-file=b"}, []string{"b"}, nil, true},
	} {
		if files, vars, all := VarFiles(tt.env); !slices.Equal(files, tt.files) || !slices.Equal(vars, tt.vars) || all != tt.all {
			t.Errorf("%q: %q, %q, %t; want %q, %q, %t", tt.env, files, vars, all, tt.files, tt.vars, tt.all)
		}
	}
	// The names are those of the engine: elsewhere than on Windows, it does not
	// look at another case.
	files, _, _ := VarFiles([]string{"TF_CLI_ARGS_PLAN=-var-file=a"})
	if windows := runtime.GOOS == "windows"; (len(files) == 1) != windows {
		t.Errorf("a name in capitals: %q", files)
	}
}

func TestSplit(t *testing.T) {
	for value, want := range map[string][]string{
		"": nil, "  a\t b\r\nc ": {"a", "b", "c"},
		`'a b' "c d" e\ f g'h'i`:      {"a b", "c d", "e f", "ghi"},
		`'\n $(x) "q" ;' "it's \"\\"`: {`\n $(x) "q" ;`, `it's "\`},
		"'a\nb' $x":                   {"a\nb", "$x"},
	} {
		got, err := split(value)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %q, %v; want %q", value, got, err, want)
		}
		// What quote writes is read back.
		var again []string
		for _, w := range got {
			again = append(again, quote(w))
		}
		if back, err := split(strings.Join(again, " ")); err != nil || !slices.Equal(back, got) {
			t.Errorf("%q: read back as %q, %v", value, back, err)
		}
	}
	// The versions of the engines read these in different ways, or not at all.
	for _, value := range []string{"'a", `"a`, `a\`, `a\nb`, `"a\tb"`, "a;b", "a&b", "a|b", "a>b", "a<b", "a`b`", "$(a)", "a)", "a ''", `""`, "' '", `\a`, `'\'`, `'\ \'`} {
		if got, err := split(value); err == nil {
			t.Errorf("%q was read as %q", value, got)
		}
	}
}

// given is what the fake engine says of the variable for a command, and of its
// arguments.
func given(t *testing.T, err error, name string) (value string, args []string) {
	t.Helper()
	var failed *Error
	if !errors.As(err, &failed) {
		t.Fatalf("the engine did not run: %v", err)
	}
	var got struct{ Args, Env []string }
	if err := json.Unmarshal([]byte(failed.Output), &got); err != nil {
		t.Fatal(err)
	}
	return variable(got.Env, name), got.Args
}

// What reads objects beside a plan gets the values of the plan, and the apply
// of a saved plan does not.
func TestReadingGetsTheValuesOfThePlan(t *testing.T) {
	ctx := context.Background()
	refresh := func(d *Dir) error { return d.Refresh(ctx, []string{"a.b"}) }
	load := func(d *Dir) error { return d.Import(ctx, "a.b", "id") }
	for _, tt := range []struct{ plan, own, want string }{
		{"-parallelism=5 -no-color", "-no-color", "-no-color"},
		{"-var-file=a -parallelism=5", "", "'-var-file=a'"},
		{`-var 'p=it'\''s; $(x)' -no-color --var-file "a b" -var-file=c`, "-lock-timeout=1s", `'-var=p=it'\''s; $(x)' '-var-file=a b' '-var-file=c' -lock-timeout=1s`},
		{"-var-file=a -var-file=b -var-file=a", "", "'-var-file=b' '-var-file=a'"},
		// Given already, in whatever form.
		{"-var-file=a -var r=1", "-no-color --var-file 'a' -var=r=1", "-no-color --var-file 'a' -var=r=1"},
	} {
		d := openFake(t, "args", "TF_CLI_ARGS_plan="+tt.plan)
		for name, run := range map[string]func(*Dir) error{"TF_CLI_ARGS_apply": refresh, "TF_CLI_ARGS_import": load} {
			got, args := given(t, run(d.With(name+"="+tt.own)), name)
			if got != tt.want {
				t.Errorf("%s with %s: %s; want %s", tt.plan, name, got, tt.want)
			}
			// Every user of the machine can see the arguments of a process.
			if strings.Contains(strings.Join(args, " "), "-var") {
				t.Errorf("a value is among the arguments: %q", args)
			}
		}
		if tt.own == "" {
			file := filepath.Join(t.TempDir(), "plan")
			if got, args := given(t, d.Apply(ctx, file, nil), "TF_CLI_ARGS_apply"); got != "" || strings.Contains(strings.Join(args, " "), "-var") {
				t.Errorf("the apply of a saved plan got %s, %q", got, args)
			}
		}
	}
}

// Nothing runs where the commands would read with other values, and the first
// command comes before anything is reserved. An error does not repeat a value.
func TestValuesThatContradictEachOther(t *testing.T) {
	for _, tt := range []struct {
		env   []string
		names string
	}{
		{[]string{"TF_CLI_ARGS_plan=-var=p=secret", "TF_CLI_ARGS_apply=-var=p=secret2"}, "TF_CLI_ARGS_apply"},
		{[]string{"TF_CLI_ARGS_plan=-var-file=secret", "TF_CLI_ARGS_import=-var-file=secret -var-file=x"}, "TF_CLI_ARGS_import"},
		{[]string{"TF_CLI_ARGS_import=-var=p=secret"}, "TF_CLI_ARGS_import"},
		{[]string{"TF_CLI_ARGS_plan=-var=p=secret;x"}, "TF_CLI_ARGS_plan"},
		{[]string{"TF_CLI_ARGS_plan=-var 'p=secret"}, "TF_CLI_ARGS_plan"},
		{[]string{"TF_CLI_ARGS_plan=-var-file=secret", "TF_CLI_ARGS_apply=-no-color;"}, "TF_CLI_ARGS_apply"},
		{[]string{"TF_CLI_ARGS_plan=-no-color -var"}, "TF_CLI_ARGS_plan"},
		// Not an option, but a part of a value.
		{[]string{"TF_CLI_ARGS_plan=-var 'p=x -secret'"}, "TF_CLI_ARGS_plan"},
	} {
		t.Setenv(fakeEnv, "args")
		_, err := Open(context.Background(), os.Args[0], t.TempDir(), tt.env...)
		var ran *Error
		if err == nil || errors.As(err, &ran) || !strings.Contains(err.Error(), tt.names) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", tt.env, err)
		}
	}
}
