package engine

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
)

// This file is about the values of variables that the environment gives a plan
// with -var and -var-file. An engine adds TF_CLI_ARGS_plan to a plan alone, but
// Refresh, which is an apply to it, and Import read real objects as well, and
// must look for them where the plan did (DESIGN.md 13.6, "Options from the
// environment").

const planArgs = "TF_CLI_ARGS_plan"

// readingArgs are the variables for the commands that read objects beside a plan.
var readingArgs = []string{"TF_CLI_ARGS_apply", "TF_CLI_ARGS_import"}

// planValues returns the options -var and -var-file that the environment gives
// a plan, each as one word and in the order in which they count: of two that
// give a variable its value, the later one does.
//
// It is an error if the variable for an apply or an import has such options,
// too, and not the same: nothing says then with which values an object is to be
// read. The errors name no option with its value, which can be a secret.
func planValues(env []string) ([]string, error) {
	names := append([]string{planArgs}, readingArgs...)
	if !slices.ContainsFunc(names, func(name string) bool { return strings.Contains(variable(env, name), "-var") }) {
		return nil, nil
	}
	given := map[string][]string{}
	for _, name := range names {
		var err error
		if given[name], err = valueOptions(variable(env, name)); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	for _, name := range readingArgs {
		if len(given[name]) > 0 && !slices.Equal(given[name], given[planArgs]) {
			return nil, fmt.Errorf("the options -var and -var-file in %s are not those in %s. tfbraid reads resources with a plan, an apply, and an import, "+
				"and must read them with the same values. It passes the options in %s on to the others by itself: "+
				"put them there, and take -var and -var-file out of %s", name, planArgs, planArgs, name)
		}
	}
	return given[planArgs], nil
}

// reading returns d for a command that reads objects, with the values that a
// plan gets. They go into the environment of that command and not into its
// arguments, which every user of the machine can see. A command that has them
// already gets them once. Where planValues has an error, the command itself is
// refused with it.
func (d *Dir) reading(command string) *Dir {
	env := slices.Concat(os.Environ(), d.env)
	values, err := planValues(env)
	name := "TF_CLI_ARGS_" + command
	own, ownErr := valueOptions(variable(env, name))
	if err != nil || ownErr != nil || len(values) == 0 || len(own) > 0 {
		return d
	}
	var args []string
	for _, option := range values {
		args = append(args, quote(option))
	}
	return d.With(name + "=" + strings.TrimSpace(strings.Join(args, " ")+" "+variable(env, name)))
}

// variable returns the value that a variable of the environment has for a
// process: the last one counts.
func variable(env []string, name string) (value string) {
	for _, v := range env {
		n, content, _ := strings.Cut(v, "=")
		if n == name || runtime.GOOS == "windows" && strings.EqualFold(n, name) {
			value = content
		}
	}
	return value
}

// valueOptions returns the options -var and -var-file in the value of a
// variable for a command. Of one that is there twice, the later one counts and
// the earlier one changes nothing.
func valueOptions(value string) (options []string, err error) {
	words, err := split(value)
	if err != nil {
		return nil, err
	}
	for i := 0; i < len(words); i++ {
		option, content, there := strings.Cut(words[i], "=")
		option = "-" + strings.TrimLeft(option, "-")
		if !slices.Contains([]string{"-var", "-var-file", "-parallelism", "-lock-timeout"}, option) {
			continue
		}
		if !there {
			if i++; i == len(words) {
				return nil, errors.New("the last option lacks its value")
			}
			content = words[i]
		}
		if option == "-var" || option == "-var-file" {
			whole := option + "=" + content
			options = append(slices.DeleteFunc(options, func(o string) bool { return o == whole }), whole)
		}
	}
	return options, nil
}

var errSplit = errors.New("the versions of the engines do not all read this value alike. Put each option with a special character " +
	"into single quotes, as in '-var=name=value', and close every quote; an empty word, \\n, and \\t are not possible outside of them")

// split takes the value of a variable for a command apart as the engines do,
// with the package go-shellwords: at white space, with quotes and backslashes
// as in a shell, and with nothing expanded. Its versions differ, and so do the
// engines from 1.6 on: one takes \n for an n and another for a line break, some
// drop an empty word, and all stop reading at a semicolon and the like. What is
// not the same for all of them is an error here.
func split(value string) (words []string, err error) {
	var word strings.Builder
	var quoted rune // the quote that is open
	escaped, begun, plain := false, false, false
	end := func() bool {
		alike := !begun || plain
		if begun {
			words = append(words, word.String())
		}
		word.Reset()
		begun, plain = false, false
		return alike
	}
	for _, r := range value {
		space := strings.ContainsRune(" \t\r\n", r)
		switch {
		case escaped:
			if r == 'n' || r == 't' {
				return nil, errSplit
			}
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quoted != '\'':
			escaped, begun = true, true
		case r == quoted:
			quoted = 0
		case quoted == 0 && (r == '\'' || r == '"'):
			quoted, begun = r, true
		case quoted == 0 && space:
			if !end() {
				return nil, errSplit
			}
		case quoted == 0 && strings.ContainsRune("`();&|<>", r):
			return nil, errSplit
		default:
			word.WriteRune(r)
			// A word of nothing but escapes, spaces, and backslashes in single
			// quotes is one that some drop.
			begun, plain = true, plain || !space && r != '\\'
		}
	}
	if escaped || quoted != 0 || !end() {
		return nil, errSplit
	}
	return words, nil
}

// quote writes a word so that every engine reads it as it is (split). That
// holds for a word that begins with an option: one of nothing but single quotes
// is one that some drop.
func quote(word string) string { return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'" }

// VarFiles returns the files of values that the environment tells the engine to
// read, as they are written and in the order in which they count: the last one
// that has a variable gives it its value. vars are the names of the variables
// that get their value by itself, with -var: that value is of this run, and may
// not be the one that an object was made with.
//
// A plan, a refresh, and an import all get them (planValues). all is false where
// the environment does not say what they get. No command runs then: the first
// one is refused, by tfbraid or, for such an option in TF_CLI_ARGS, by the
// engine.
func VarFiles(env []string) (files, vars []string, all bool) {
	values, err := planValues(env)
	all = err == nil && !strings.Contains(variable(env, "TF_CLI_ARGS"), "-var")
	for _, v := range values {
		if file, ok := strings.CutPrefix(v, "-var-file="); ok {
			files, all = append(files, file), all && file != ""
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(v, "-var="), "=")
		vars = append(vars, name)
	}
	return files, vars, all
}
