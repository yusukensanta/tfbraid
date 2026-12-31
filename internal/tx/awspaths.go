package tx

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/regular"
)

// This file is about the files that the settings of AWS name in turn: a token,
// certificates, and what a command reads. They say as much as the settings
// themselves with which account tfbraid and the engine work, and which server
// they trust. So each is found as its readers find it, tfbraid where it runs
// and the engine in the root module, and one that the repository has is
// compared with the base as the settings are (DESIGN.md 13.10).

// awsFileVariables are the variables of the environment that name one file
// which is no file with settings: a token that is exchanged for credentials,
// or the certificates of the servers.
var awsFileVariables = []string{"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CA_BUNDLE", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"}

// from returns the path that a reader which runs in dir takes name for.
// Nothing is made shorter: a link can be on the way. told is false where
// that cannot be told: the path is in the directory that the reader has on
// another drive.
func from(dir, name string) (path string, told bool) {
	if filepath.IsAbs(name) {
		return name, true
	}
	drive := filepath.VolumeName(name)
	rest := name[len(drive):]
	switch {
	case drive != "" && !strings.EqualFold(drive, filepath.VolumeName(dir)):
		return "", false
	case rest != "" && os.IsPathSeparator(rest[0]):
		return filepath.VolumeName(dir) + rest, true // from the top of the drive
	}
	return dir + string(filepath.Separator) + rest, true
}

// told refuses a path in the settings of AWS that has a drive and is not
// whole: it is in the directory that its reader has on that drive, and nobody
// here knows which that is. by is what names it.
func told(name, by string) error {
	if filepath.VolumeName(name) != "" && !filepath.IsAbs(name) {
		return errtext.Errorf("%s names the path %s, which is in the directory that its reader has on that drive: tfbraid cannot tell which file that is. Write the whole path", by, errtext.Name(name))
	}
	return nil
}

// toldByVariables is told for the variables of AWS that name a file.
func toldByVariables() error {
	for _, v := range append(slices.Clone(awsVariables), awsFileVariables...) {
		if err := told(os.Getenv(v), "the variable "+v); err != nil {
			return err
		}
	}
	return nil
}

// awsPathSetting finds a setting of a file with settings of AWS whose value is
// the path of a file, or a command. Its readers take "=" between the two, and
// some of them ":" as well.
var awsPathSetting = regexp.MustCompile(`(?im)^[ \t]*(web_identity_token_file|ca_bundle|credential_process)[ \t]*[=:](.*)$`)

// namedInSettings reads the files with settings of AWS that are there, and
// returns the files that they name, as lead finds each, with what leads to it.
func namedInSettings(files []settingsFile, lead func(name string) []string) ([]settingsFile, error) {
	var named []settingsFile
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f.name] {
			continue
		}
		seen[f.name] = true
		if info, err := os.Stat(f.name); err != nil || info.IsDir() {
			continue // nobody can read it, or no reader of these takes one
		}
		// What is no file, as the device that stands for no settings, names
		// nothing. Neither does a file that tfbraid may not read: its other
		// readers run as the same user.
		data, err := regular.ReadPath(f.name)
		if err != nil {
			continue
		}
		for _, m := range awsPathSetting.FindAllStringSubmatch(string(data), -1) {
			setting, value := strings.ToLower(m[1]), strings.TrimSpace(m[2])
			paths := []string{value}
			if setting == "credential_process" {
				paths = pathsOfCommand(value)
			} else if before, cut := cutComment(value); cut {
				paths = append(paths, before) // some readers take the rest of the line for a comment
			}
			by := "the setting " + setting + " of a file with settings of AWS"
			for _, path := range paths {
				if err := told(path, by); err != nil {
					return nil, err
				}
				named = append(named, filesBy(lead(path), by)...)
			}
		}
	}
	return named, nil
}

// cutComment cuts a value at a comment that follows it on its line.
func cutComment(value string) (string, bool) {
	at := strings.IndexAny(value, "#;")
	if at <= 0 || value[at-1] != ' ' && value[at-1] != '\t' {
		return value, false
	}
	return strings.TrimSpace(value[:at]), true
}

// pathsOfCommand returns the words of a command that are paths: each that is a
// whole path, and each that has a separator of paths in it. A program that is
// looked for in PATH is none. A word with a colon is none either, as an ARN or
// a URL, but for the colon of a drive, and neither is one that the shell puts
// something in front of. Where an option has its value after "=", and where
// the shell sends output to a file, the value and the file are the word. A
// word with blanks, which was between quotes, is read as a command if it is no
// whole path. It finds what is written plainly, and not every way to write a
// command.
func pathsOfCommand(command string) []string {
	var out []string
	for _, word := range words(command) {
		if strings.HasPrefix(word, "-") {
			_, value, has := strings.Cut(word, "=")
			if !has {
				continue
			}
			word = value
		}
		if at := strings.LastIndexAny(word, "<>"); at >= 0 {
			word = word[at+1:]
		}
		if word == "" || strings.ContainsAny(word[:1], "$~%") {
			continue
		}
		if filepath.IsAbs(word) {
			out = append(out, word)
			continue
		}
		if strings.ContainsAny(word, " \t") {
			out = append(out, pathsOfCommand(word)...)
			continue
		}
		separators := "/"
		if filepath.Separator != '/' {
			separators += string(filepath.Separator)
			if strings.HasPrefix(word, "/") && !strings.ContainsAny(word[1:], separators) {
				continue // an option, as they are written where the separator is another one
			}
		}
		rest := strings.TrimPrefix(word, filepath.VolumeName(word))
		if rest != word || strings.ContainsAny(rest, separators) && !strings.Contains(rest, ":") {
			out = append(out, word)
		}
	}
	return out
}

// words splits a command at its blanks, but for those between quotes.
func words(command string) []string {
	var out []string
	var word strings.Builder
	quote, any := rune(0), false
	for _, r := range command {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(r)
		case r == '"' || r == '\'':
			quote, any = r, true
		case r == ' ' || r == '\t':
			if any {
				out = append(out, word.String())
			}
			word.Reset()
			any = false
		default:
			word.WriteRune(r)
			any = true
		}
	}
	if any {
		out = append(out, word.String())
	}
	return out
}

// filesOfSettings refuses a file that the files with settings of AWS name, a
// token, certificates, or what a command reads, where the repository has it
// otherwise than the commit base does. The files with settings are read
// wherever they are: one that the job wrote can name a file of the repository.
func filesOfSettings(ctx context.Context, repo, base string, files []settingsFile, lead func(name string) []string) error {
	named, err := namedInSettings(files, lead)
	if err != nil {
		return err
	}
	return asTheBaseHas(ctx, repo, base, named, false)
}
