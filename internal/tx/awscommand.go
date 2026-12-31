package tx

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// This file is about the command of a credential_process where another commit
// than the base is checked out (DESIGN.md 13.10). The command gives tfbraid
// and the engine their credentials, and a program of the repository can read
// other files of it. So no file that the command names there is compared with
// the base: a command that names anything of the checkout is refused, and so
// is one that tfbraid cannot read for the files that it runs. What passes is
// a program outside of the checkout with plain arguments that name nothing of
// it. What that program does is not followed.

// withDrives says that paths have the form of a system with drives, where the
// command runs through another shell than sh.
const withDrives = filepath.Separator == '\\'

// signsOfShell are the signs that a shell reads in its own way, or that make
// one word stand for other words. A command with one of them is not read.
// Where paths have drives, the backslash separates the parts of a path, and a
// name can have a tilde or, between double quotes, parentheses.
func signsOfShell() (anywhere, outsideOfQuotes string) {
	const always = "$`;|&<>*?[]{}#!\n\r"
	if withDrives {
		return always + "%^", "()"
	}
	return always + `()~\`, ""
}

// runsOtherCode are the names of programs that take what they run from the
// directory that they run in, from their arguments, or from another command:
// shells, interpreters, and tools that build or run a project. With true, the
// name refuses a command wherever it is a word of it. With false, it does so
// as the program of the command only: the name is also a common word, or the
// program runs the command that follows it.
var runsOtherCode = map[string]bool{
	// Shells, and what a shell reads as code.
	"sh": true, "bash": true, "dash": true, "zsh": true, "ksh": true, "mksh": true, "ash": true, "fish": true, "csh": true, "tcsh": true,
	"busybox": true, "cmd": true, "powershell": true, "pwsh": true, "wsl": true, "eval": true, "source": true, "trap": true,
	// Interpreters.
	"python": true, "pypy": true, "perl": true, "ruby": true, "node": true, "nodejs": true, "deno": true, "bun": true, "php": true,
	"lua": true, "luajit": true, "tclsh": true, "awk": true, "gawk": true, "mawk": true, "nawk": true, "sed": true, "java": true,
	"jshell": true, "groovy": true, "scala": true, "kotlin": true, "dotnet": true, "rscript": true, "osascript": true, "cscript": true,
	"wscript": true, "mshta": true, "julia": true, "elixir": true, "escript": true, "tsx": true, "ts-node": true,
	// Tools that build or run a project, and read its files for that.
	"make": true, "gmake": true, "nmake": true, "cmake": true, "ninja": true, "bazel": true, "bazelisk": true, "go": true, "cargo": true,
	"npm": true, "npx": true, "pnpm": true, "pnpx": true, "yarn": true, "pip": true, "pipx": true, "pipenv": true, "poetry": true,
	"uvx": true, "tox": true, "nox": true, "conda": true, "bundle": true, "bundler": true, "rake": true, "gem": true, "gradle": true,
	"gradlew": true, "mvn": true, "mvnw": true, "sbt": true, "composer": true, "direnv": true, "mise": true, "asdf": true, "git": true,
	"docker": true, "podman": true, "docker-compose": true, "terraform": true, "tofu": true, "terragrunt": true,
	// As the program only.
	"py": false, "uv": false, "task": false, "just": false, "mix": false, "stack": false, "ant": false, "expect": false, "wish": false,
	"swift": false, "mono": false, "erl": false, "hatch": false, "pdm": false, "lein": false,
	"env": false, "exec": false, "command": false, "builtin": false, "nice": false, "nohup": false, "timeout": false, "time": false,
	"sudo": false, "doas": false, "su": false, "setsid": false, "stdbuf": false, "xargs": false, "find": false, "chroot": false,
	"ionice": false, "taskset": false, "script": false, "watch": false, "strace": false, "flock": false, "parallel": false,
	"start": false, "call": false, "runas": false,
}

// nameOfProgram returns the name by which a word would be a program of
// runsOtherCode: without its directories, in small letters, and without the
// ending of a program or a version, as python3.12 and Bash.EXE have them.
func nameOfProgram(word string) string {
	separators := "/"
	if withDrives {
		separators += `\`
	}
	name := strings.ToLower(word[strings.LastIndexAny(word, separators)+1:])
	for _, ending := range []string{".exe", ".com", ".bat", ".cmd"} {
		name = strings.TrimSuffix(name, ending)
	}
	if short := strings.TrimRight(name, "0123456789."); short != "" {
		name = short
	}
	return name
}

// assignment finds a word that sets a variable for the command, as a shell
// reads one in front of the program.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// partsOfWord returns what a word of a command can name: the word, and what
// follows each "=" in it, as the value of an option or of a variable. Where
// the word sets a variable in front of the program, each part of a list in
// the value counts as well, as the directories of PATH.
func partsOfWord(word string, sets bool) []string {
	parts := []string{word}
	for at, r := range word {
		if r == '=' {
			parts = append(parts, word[at+1:])
		}
	}
	if _, value, _ := strings.Cut(word, "="); sets {
		parts = append(parts, filepath.SplitList(value)...)
	}
	return parts
}

// inCheckout reports whether the path is something in the checkout top, or
// leads there or through it by a link. top has no link in it. Whether git
// tracks it is not asked: a file that only lies in the checkout lies beside
// the files of the change. found is false where nothing is at the path.
func inCheckout(top, path string) (in, found bool) {
	if _, err := os.Lstat(path); err != nil {
		return false, false
	}
	real, links, err := config.Way(path)
	if err != nil {
		// A link that leads to nothing, or in a circle. Where it lies counts.
		at := strings.LastIndexAny(path, string(filepath.Separator)+"/")
		if real, links, err = config.Way(path[:at+1]); err != nil {
			return true, true // nobody here knows where it is
		}
		real = filepath.Join(real, path[at+1:])
	}
	for _, at := range append(links, real) {
		if config.Under(top, at) {
			return true, true
		}
	}
	return false, true
}

// commandOutsideOfCheckout refuses the command of a credential_process unless
// it is a program outside of the checkout top with plain arguments that name
// nothing in it. It is asked where another commit than the base is checked
// out. by is what names the command, and lead returns the paths that a name
// in it stands for, in each directory that the command runs in.
//
// A word names something of the checkout if it is there as it is written, as
// what follows a "=" in it, or as a part of a list that a variable in front of
// the program is set to. A word that is a name alone, with no separator
// of paths and no "=", and that is not the program, names something only if
// that is no directory: a name alone of a directory is what a profile or an
// environment is called, the tools that run a directory by such a name are
// in runsOtherCode, and what a program does with its arguments is not
// followed in any case. A word without a directory is looked for in the
// directories that the command runs in, and the program in those of PATH as
// well, with the endings of PATHEXT where paths have drives.
//
// A command cannot be read if it has a sign that a shell reads in its own way
// or a quote that is not closed, or if a word of it is a program of
// runsOtherCode. The words of the command are never in the error but for the
// one that is refused: an argument can be a secret.
func commandOutsideOfCheckout(top, command, by string, lead func(name string) []string) error {
	list, closed := wordsOf(command)
	if len(list) == 0 {
		return nil // no program, which the reader of the setting says
	}
	names := func(word, path string) error {
		return ofCommand(errtext.Errorf("the command that %s names has the word %s, which stands for %s, a file or a directory of the repository or in the checkout, "+
			"and another commit than the base is checked out: what the command runs or reads there can be of the change, and a program of the repository can read other files of it. "+
			"Such a file is not compared with the base. Run tfbraid in a checkout of the base, where plan and apply take the change by -head, "+
			"get the credentials in a step before this one, or name a program outside of the checkout by its whole path, with arguments that name nothing in the checkout",
			by, errtext.Name(word), errtext.Name(path)), top, path, true)
	}
	unread := func(why errtext.Text) error {
		return ofCommand(errtext.Errorf("the command that %s names cannot be read for the files that it runs: %s. Another commit than the base is checked out, "+
			"so a file of the change can be among them. Write the command as a program outside of the checkout, by its whole path or as PATH has it, with plain arguments, "+
			"and put everything else into that program. Or run tfbraid in a checkout of the base, where plan and apply take the change by -head, or get the credentials in a step before this one",
			by, why), top, "", false)
	}
	// The words with blanks are read once more as commands of their own: a
	// program can take one for a command.
	separators := "/"
	if withDrives {
		separators += `\`
	}
	all, program := []string{}, -1
	for i, word := range list {
		if program < 0 && !(assignment.MatchString(word) && !withDrives) {
			program = len(all)
		}
		all = append(all, word)
		if strings.ContainsAny(word, " \t") {
			all = append(all, strings.Fields(word)...)
		}
		if i > 255 {
			return unread(errtext.Own("it has more words than tfbraid reads"))
		}
	}
	for i, word := range all {
		for _, part := range partsOfWord(word, program < 0 || i < program) {
			if err := told(part, by); err != nil {
				return err
			}
			places := lead(part)
			if i == program && part == word && filepath.Base(word) == word && filepath.VolumeName(word) == "" {
				places = append(places, inPath(word, lead)...)
			}
			// A name alone that is not the program is refused for a file, and
			// not for a directory: profiles and environments are called as
			// directories are.
			nameAlone := i != program && part == word && !strings.ContainsAny(word, separators+"=") && word != "." && word != ".." && filepath.VolumeName(word) == ""
			for _, path := range places {
				if in, _ := inCheckout(top, path); !in {
					continue
				}
				if info, err := os.Stat(path); nameAlone && err == nil && info.IsDir() {
					continue
				}
				return names(word, path)
			}
		}
	}
	anywhere, outside := signsOfShell()
	quote := rune(0)
	for _, r := range command {
		switch {
		case strings.ContainsRune(anywhere, r), quote != '"' && strings.ContainsRune(outside, r):
			return unread(errtext.Own("it has a sign that a shell reads in its own way, or that makes a word stand for other words, as $ ; | & < > ( ) * and ? are"))
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		case r == quote:
			quote = 0
		}
	}
	if !closed {
		return unread(errtext.Own("a quote in it is not closed"))
	}
	for i, word := range all {
		if always, is := runsOtherCode[nameOfProgram(word)]; is && (always || i == program) {
			return unread(errtext.Own("the word ").Then(errtext.Name(word)).Then(errtext.Own(" is a shell, an interpreter, a tool that builds or runs a project, or a program that runs another command. " +
				"Such a program takes what it runs from its arguments or from the directory that it runs in, which is in the checkout")))
		}
	}
	return nil
}

// inPath returns the places where a program without a directory in its name
// is looked for: the directories of PATH, of which one that is not whole is
// in the directory that the command runs in. Where paths have drives, the
// name is tried with each ending of PATHEXT, in the directory that the
// command runs in as well.
func inPath(program string, lead func(name string) []string) []string {
	names := []string{program}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if withDrives {
		endings := os.Getenv("PATHEXT")
		if endings == "" {
			endings = ".COM;.EXE;.BAT;.CMD"
		}
		for _, ending := range filepath.SplitList(endings) {
			names = append(names, program+ending)
		}
		dirs = append(dirs, "")
	}
	var out []string
	for _, dir := range dirs {
		for _, name := range names {
			if dir != "" {
				name = dir + string(filepath.Separator) + name
			}
			out = append(out, lead(name)...)
		}
	}
	return out
}

// anotherCommit reports whether another commit than base is checked out in
// the repository. Where the checkout is the base, nothing is of a change.
func anotherCommit(ctx context.Context, repo, base string) (bool, error) {
	is, err := config.ResolveCommit(ctx, repo, base)
	if err != nil {
		return false, err
	}
	head, err := config.ResolveCommit(ctx, repo, "HEAD")
	return err != nil || head != is, nil
}
