package engine

import (
	"slices"
	"strings"
)

// VarFiles returns the files of values that the environment tells the engine
// to read, by -var-file in TF_CLI_ARGS or in one of the variables for a
// command, as they are written and in order. all is false if there is one that
// this does not tell: the engine splits the options as a shell does, and
// nothing here takes quotes and escapes apart. Nor is it told where a plan and
// an apply are given different ones: Refresh is an apply to the engine, and
// then reads the objects with other values than a plan has.
func VarFiles(env []string) (files []string, all bool) {
	all = true
	ofPlan, ofApply := "", ""
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		if upper := strings.ToUpper(name); upper != "TF_CLI_ARGS" && !strings.HasPrefix(upper, "TF_CLI_ARGS_") || !strings.Contains(value, "var-file") {
			continue
		}
		if strings.ContainsAny(value, "\"'\\$`") {
			all = false
			continue
		}
		words := strings.Fields(value)
		for i, word := range words {
			option, file, given := strings.Cut(word, "=")
			if strings.TrimLeft(option, "-") != "var-file" || option == "var-file" {
				continue
			}
			if !given && i+1 < len(words) {
				file = words[i+1]
			}
			if file == "" {
				all = false
			} else if !slices.Contains(files, file) {
				files = append(files, file)
			}
			switch strings.ToUpper(name) {
			case "TF_CLI_ARGS_PLAN":
				ofPlan += file + "\n"
			case "TF_CLI_ARGS_APPLY":
				ofApply += file + "\n"
			}
		}
	}
	return files, all && ofPlan == ofApply
}
