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

// The names of programs that take what they run from the directory that they
// run in, from their arguments, or from another command, in three kinds. A
// command with such a name cannot be read for the files that it runs. The
// kinds differ in where a word counts as the name: the name of a tool or of
// a program that runs another one is also what profiles, roles and sessions
// are called. The lists are lists: a program that is on none passes.

// shellsAndInterpreters refuse a command wherever one is a word of it, also
// as what follows a "=" in a word. A name that begins with "qemu-" counts.
var shellsAndInterpreters = namesOf(
	"sh bash dash zsh ksh mksh ash fish csh tcsh rbash rksh yash elvish nu xonsh osh ion busybox cmd powershell pwsh wsl",
	"python pythonw ipython pypy perl ruby node nodejs deno bun php lua luajit tclsh awk gawk mawk nawk sed java jshell jbang groovy scala kotlin",
	"clojure bb racket guile dotnet rscript osascript cscript wscript mshta julia elixir escript tsx ts-node wine wasmtime",
)

// projectTools build or run a project, and read its files for that. One
// refuses a command as its program, and as the word behind a word "--",
// which is where a program hands over to another one.
var projectTools = namesOf(
	"make gmake nmake bmake pmake remake cmake ninja scons meson bazel bazelisk buck pants earthly go cargo npm npx pnpm pnpx yarn grunt gulp nx turbo lerna volta",
	"pip pipx pipenv poetry uv uvx tox nox pytest doit invoke fab conda pixi rye hatch pdm py bundle bundler rake gem gradle gradlew mvn mvnw sbt ant lein mix stack",
	"composer direnv mise asdf nix nix-shell nix-build devbox git docker podman docker-compose kubectl helm packer ansible-playbook terraform tofu terragrunt",
	"task just erl swift mono expect wish",
)

// wrappers run the command behind them, or take it for code as a shell
// does. One refuses a command in the places of projectTools.
var wrappers = namesOf(
	"env exec command builtin eval source trap nice nohup timeout time ts chronic unbuffer sudo doas su runuser pkexec gosu setpriv setsid stdbuf xargs find parallel",
	"chroot ionice taskset chrt numactl prlimit nsenter unshare bwrap systemd-run tini dumb-init script watch strace ltrace valgrind flock",
	"torsocks proxychains faketime setarch linux64 arch doppler chamber sops dotenv start call runas",
)

func namesOf(lists ...string) map[string]bool {
	out := map[string]bool{}
	for _, list := range lists {
		for _, name := range strings.Fields(list) {
			out[name] = true
		}
	}
	return out
}

// endOfVersion finds the version at the end of the name of a program, as
// bash-5.2, python3.12m and node-18 have one. It takes two letters behind
// the digits at most, so that a name as go2rtc is no go.
var endOfVersion = regexp.MustCompile(`[-.]?[0-9][0-9.]*[a-z]{0,2}$`)

// nameOfProgram returns the name by which a word would be a program of the
// lists: without its directories, in small letters, and without the endings
// of a program, of a build, and of a version, as python3.12-dbg, sh.distrib
// and Bash.EXE have them. A word with a colon that is not the one of a drive,
// as an ARN or a URL, is the name of no program: ok is false.
func nameOfProgram(word string) (name string, ok bool) {
	if strings.Contains(word[len(filepath.VolumeName(word)):], ":") {
		return "", false
	}
	separators := "/"
	if withDrives {
		separators += `\`
	}
	name = strings.ToLower(word[strings.LastIndexAny(word, separators)+1:])
	for again := true; again; {
		again = false
		for _, ending := range []string{".exe", ".com", ".bat", ".cmd", ".distrib", ".real", ".orig", ".bin", "-dbg", "-debug", "-static"} {
			if short := strings.TrimSuffix(name, ending); short != name && short != "" {
				name, again = short, true
			}
		}
		if short := endOfVersion.ReplaceAllString(name, ""); short != name && short != "" {
			name, again = short, true
		}
	}
	return name, name != ""
}

// kindOfProgram says for which kind of program a word is taken, or "".
// first says that the word is where a program stands: the first of the
// command behind the variables, or the one behind a word "--".
func kindOfProgram(word string, first bool) errtext.Text {
	name, ok := nameOfProgram(word)
	switch {
	case !ok:
	case shellsAndInterpreters[name] || strings.HasPrefix(name, "qemu-"):
		return errtext.Own(" is taken for a shell or an interpreter, which takes what it runs from its arguments or from the directory that it runs in. " +
			"Such a name is refused wherever it is a word of the command, also behind a \"=\"")
	case first && projectTools[name]:
		return errtext.Own(" is taken for a tool that builds or runs a project, which reads the files of the directory that it runs in. " +
			"Such a name is refused as the program of the command and behind a word \"--\", and passes as another argument")
	case first && wrappers[name]:
		return errtext.Own(" is taken for a program that runs the command behind it, so that tfbraid would have to read that one as well. " +
			"Such a name is refused as the program of the command and behind a word \"--\", and passes as another argument")
	}
	return errtext.Text{}
}

// assignment finds a word that sets a variable for the command, or adds to
// one, as a shell reads it in front of the program.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)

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
// out, or where the files of the work tree are not those of the commit. by
// is what names the command, and lead returns the paths that a name in it
// stands for, in each directory that the command runs in.
//
// A command cannot be read if it has a sign that a shell reads in its own way
// or a quote that is not closed. That is asked first: a word beside such a
// sign is not what the shell takes for a word.
//
// A word names something of the checkout if it is there as it is written, as
// what follows a "=" in it, or as a part of a list that a variable in front of
// the program is set to. A word without a directory is looked for in the
// directories that the command runs in, and in those of PATH, with the
// endings of PATHEXT where paths have drives. A word that is a name alone,
// with no separator of paths and no "=", and that is not the program, names
// something only if that is no directory: a name alone of a directory is
// what a profile or an environment is called, and what a program does with
// its arguments is not followed in any case.
//
// A command cannot be read either if a word of it is the name of a program
// that takes what it runs from elsewhere (kindOfProgram). The words of the
// command are never in the error but for the one that is refused: an
// argument can be a secret.
func commandOutsideOfCheckout(top, command, by string, lead func(name string) []string) error {
	list, closed := wordsOf(command)
	if len(list) == 0 {
		return nil // no program, which the reader of the setting says
	}
	names := func(word, path string) error {
		return ofCommand(errtext.Errorf("the command that %s names has the word %s, which stands for %s, a file or a directory of the repository or in the checkout, "+
			"and another commit than the base is checked out, or the files here are not those of the commit: what the command runs or reads there can be of the change, and a program of the repository can read other files of it. "+
			"Such a file is not compared with the base. Run tfbraid in a checkout of the base, where plan and apply take the change by -head, "+
			"get the credentials in a step before this one, or name a program outside of the checkout by its whole path, with arguments that name nothing in the checkout",
			by, errtext.Name(word), errtext.Name(path)), top, path, true)
	}
	unread := func(why errtext.Text) error {
		return ofCommand(errtext.Errorf("the command that %s names cannot be read for the files that it runs: %s. Another commit than the base is checked out, or the files here are not those of the commit, "+
			"so a file of the change can be among them. Name a program outside of the checkout by its whole path, with plain arguments, "+
			"and put everything else into that program, as a script outside of the checkout. Or run tfbraid in a checkout of the base, where plan and apply take the change by -head, or get the credentials in a step before this one",
			by, why), top, "", false)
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
	if len(list) > 256 {
		return unread(errtext.Own("it has more words than tfbraid reads"))
	}
	separators := "/"
	if withDrives {
		separators += `\`
	}
	// The words with blanks are read once more as commands of their own: a
	// program can take one for a command. first has the places where a
	// program stands, and sets those of the variables in front of it.
	type place struct {
		word                 string
		program, first, sets bool
	}
	var all []place
	begun, behindDashes := false, false
	for _, word := range list {
		at := place{word: word, first: behindDashes}
		switch {
		case !begun && assignment.MatchString(word) && !withDrives:
			at.sets = true
		case !begun:
			at.program, at.first, begun = true, true, true
		}
		behindDashes = word == "--"
		all = append(all, at)
		if strings.ContainsAny(word, " \t") {
			for _, part := range strings.Fields(word) {
				all = append(all, place{word: part})
			}
		}
	}
	for _, at := range all {
		word := at.word
		for _, part := range partsOfWord(word, at.sets) {
			if err := told(part, by); err != nil {
				return err
			}
			places := lead(part)
			if filepath.Base(part) == part && filepath.VolumeName(part) == "" && part != "." && part != ".." {
				places = append(places, inPath(part, lead)...)
			}
			// A name alone that is not the program is refused for a file, and
			// not for a directory: profiles and environments are called as
			// directories are.
			nameAlone := !at.program && part == word && !strings.ContainsAny(word, separators+"=") && word != "." && word != ".." && filepath.VolumeName(word) == ""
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
	for _, at := range all {
		for i, part := range partsOfWord(at.word, false) {
			if kind := kindOfProgram(part, at.first && i == 0); kind != (errtext.Text{}) {
				return unread(errtext.Own("the word ").Then(errtext.Name(at.word)).Then(kind))
			}
		}
	}
	return nil
}

// inPath returns the places where a program without a directory in its name
// is looked for, and so those where a word that is such a name can be one: the directories of PATH, of which one that is not whole is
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

// anotherCommit reports whether the files of the work tree can be of a
// change: another commit than base is checked out in the repository, or the
// commit is the base and a file that git tracks is not as the commit has it,
// in the work tree or in the index, as while a merge is not committed. Git is
// asked for the files that it tracks alone: a file that a step of the job
// wrote, which git does not track, says nothing here. Where the checkout is
// the base and as the base has it, nothing is of a change.
func anotherCommit(ctx context.Context, repo, base string) (bool, error) {
	is, err := config.ResolveCommit(ctx, repo, base)
	if err != nil {
		return false, err
	}
	if head, err := config.ResolveCommit(ctx, repo, "HEAD"); err != nil || head != is {
		return true, nil
	}
	// Without the lock that lets git write down what it found: this reads.
	differs, err := gitWith(ctx, repo, []string{"GIT_OPTIONAL_LOCKS=0"}, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=untracked")
	return differs != "", err
}
