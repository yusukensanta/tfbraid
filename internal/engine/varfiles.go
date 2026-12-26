package engine

import (
	"slices"
	"strings"
)

// VarFiles returns the files of values that the environment tells the engine
// to read, by -var-file in the variables for its commands, as they are written
// and in the order in which they count: the last one that has a variable gives
// it its value.
//
// A plan, an import, and an apply read objects: Refresh is an apply to the
// engine. all is false where nothing here says with which values they do that:
//   - the three are not given the same;
//   - a value is given by itself, with -var. It is of this run, and may not be
//     the one that an object was made with;
//   - a file is named in quotes or with an escape. The engine takes those apart
//     as a shell does, and nothing here does;
//   - TF_CLI_ARGS has such an option. It goes to every command, and the first
//     one that is run refuses it.
func VarFiles(env []string) (files []string, all bool) {
	all = true
	given := map[string][]string{}
	for _, v := range env {
		name, value, _ := strings.Cut(v, "=")
		name = strings.ToUpper(name)
		if !slices.Contains([]string{"TF_CLI_ARGS", "TF_CLI_ARGS_PLAN", "TF_CLI_ARGS_APPLY", "TF_CLI_ARGS_IMPORT"}, name) || !strings.Contains(value, "-var") {
			continue
		}
		if name == "TF_CLI_ARGS" || strings.ContainsAny(value, "\"'\\$`") {
			all = false
			continue
		}
		words := strings.Fields(value)
		for i, word := range words {
			option, file, there := strings.Cut(word, "=")
			switch {
			case option == "-var", option == "--var":
				all = false
			case option != "-var-file" && option != "--var-file":
			default:
				if !there && i+1 < len(words) {
					file = words[i+1]
				}
				if file == "" {
					all = false
					continue
				}
				// Named twice, the later one counts.
				given[name] = append(slices.DeleteFunc(given[name], func(f string) bool { return f == file }), file)
			}
		}
	}
	files = given["TF_CLI_ARGS_PLAN"]
	return files, all && slices.Equal(files, given["TF_CLI_ARGS_APPLY"]) && slices.Equal(files, given["TF_CLI_ARGS_IMPORT"])
}
