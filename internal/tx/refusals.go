package tx

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// This file is about two refusals that end a command before it plans, and
// that a report has as findings with next actions: settings or credentials
// that a change can alter, and a name of the base commit that is not clear
// (DESIGN.md 13.11,
// "Refusals before a plan"). A program that reads the report is told what
// was refused and that a person has to look, where an error says it to
// people only.

// settingsOfRepository is the error of a file with settings of AWS or of the
// backend, or of a file that they name, which the repository has and a change
// can alter (asTheBaseHas, startNothing). The error has the name of the file
// and what leads to it, for the log. file is the path of the file in the
// repository of the work tree, with slashes, or "" where it is not in it:
// then only the log names it.
type settingsOfRepository struct {
	error
	file    string
	program bool // the file is as the base has it, and names a program
	// command says that the command of a credential_process was refused where
	// the files of the checkout can be of a change (commandOutsideOfCheckout):
	// it names something of the checkout, which file is, or it cannot be read
	// for the files that it runs. The file with the setting can be anywhere.
	command commandRefused
	// credentials says that the file has credentials of the coordinator, or
	// says how they are got or which server is trusted
	// (CredentialsOfRepository).
	credentials bool
}

// CredentialsOfRepository makes the error of a file with credentials of a
// coordinator that a repository has (config.InRepository) one that a report
// has as a finding, as the files with settings of AWS are (Refused). dir is
// the root module. Every other error it returns as it is: what is refused is
// not changed by it.
func CredentialsOfRepository(ctx context.Context, dir string, err error) error {
	var found config.InRepository
	if !errors.As(err, &found) {
		return err
	}
	out := settingsOfRepository{error: err, credentials: true}
	// Without a repository of the work tree, or for a file of another one,
	// there is no name that a key could have: the log has it.
	at, errAt := config.Locate(ctx, dir)
	if errAt != nil {
		return out
	}
	top, errTop := filepath.EvalSymlinks(at.Repo)
	if errTop != nil {
		return out
	}
	if rel, err := filepath.Rel(top, found.At); err == nil && rel != "." && filepath.IsLocal(rel) {
		out.file = filepath.ToSlash(rel)
	}
	return out
}

type commandRefused int

const (
	commandNamesCheckout commandRefused = iota + 1
	commandNotRead
)

// ofCommand makes the settingsOfRepository of a command that was refused.
// path is what a word of it stands for in the checkout top, or "" for a
// command that cannot be read.
func ofCommand(err error, top, path string, names bool) error {
	out := settingsOfRepository{error: err, command: commandNotRead}
	if names {
		_ = errors.As(ofRepository(err, top, path, "", false), &out)
		out.command = commandNamesCheckout
	}
	return out
}

func (e settingsOfRepository) Unwrap() error { return e.error }

// ofRepository makes the settingsOfRepository of err, an error with two
// texts. top is the repository of the work tree, with no link on the way,
// and name the file as it was found; real is where the links lead, or "".
func ofRepository(err error, top, name, real string, program bool) error {
	out := settingsOfRepository{error: err, program: program}
	if real == "" {
		real, _ = filepath.EvalSymlinks(name) // top has no link, and name can have one
	}
	for _, path := range []string{name, real} {
		if rel, err := filepath.Rel(top, path); path != "" && err == nil && filepath.IsLocal(rel) {
			out.file = filepath.ToSlash(rel)
			break
		}
	}
	return out
}

// finding is the finding of a command that refuses such settings. The names
// are in the key and in the log, and never in the message (DESIGN.md 13.10).
// What helps is a change of the job, so a person decides.
func (e settingsOfRepository) finding() report.Finding {
	f := report.Finding{Code: "SETTINGS_IN_REPOSITORY", Blocking: true, NextActions: askHuman()}
	if e.credentials {
		f.Message = "A file with the credentials of the coordinator, a file or a directory that says how they are got or which server is trusted, " +
			"or a link on the way to one, is of the repository, so a change can have altered it. These say as who tfbraid works with the coordinator, " +
			"so a change may not say them. Nothing was planned or applied. Have a step of the job write such a file outside of the repository, " +
			"or stop tracking it in git. The log of the run names the file."
		if e.file != "" {
			f.Keys = []report.Key{{Key: string(footprint.File(e.file)), Mode: string(footprint.Read)}}
			f.Message += " The key names the file, the directory, or the link."
		}
		return f
	}
	if e.command != 0 {
		f.Message = "A file with settings of AWS names a command that gives the credentials (credential_process), and the files of the checkout can be of a change: " +
			"another commit than the base is checked out, or a file that git tracks is not as the commit has it. "
		if e.command == commandNamesCheckout {
			f.Message += "A word of the command stands for a file or a directory of the repository, or for something else in the checkout: " +
				"what the command runs or reads there can be of the change, and it is not compared with the base."
		} else {
			f.Message += "tfbraid cannot read the command for the files that it runs: it has a sign that a shell reads in its own way, " +
				"a word of it is taken for a shell or an interpreter, or its program, or the word behind a word \"--\", is taken for a tool that builds or runs a project " +
				"or for a program that runs another command. A file of the change can be among those files."
		}
		f.Message += " The command says with which account tfbraid and the engine work, so a change may not say what it runs. " +
			"Nothing was planned or applied. Run tfbraid in a checkout of the base, where plan and apply take the change by -head, get the credentials in a step before this one, " +
			"or write the command as a program outside of the checkout with plain arguments that name nothing in the checkout. The log of the run names the setting and says what was found."
		if e.file != "" {
			f.Keys = []report.Key{{Key: string(footprint.File(e.file)), Mode: string(footprint.Read)}}
			f.Message += " The key names the file or the directory."
		}
		return f
	}
	f.Message = "A file with settings of AWS or of the backend, or a file that such settings name, is of the repository, " +
		"and the base does not have it as it is here: a change, a filter of git, or a newer base made the difference."
	if e.program {
		f.Message = "A file with settings of AWS or of the backend is of the repository and names a program, and another commit than the base is checked out: " +
			"the program, or a file that it reads, can be of the change."
	}
	f.Message += " These settings say with which account tfbraid and the engine work and which server they trust, so a change may not say them. " +
		"Nothing was planned or applied. Run tfbraid in a checkout of the base, where plan and apply take the change by -head, " +
		"or have a step of the job write such settings to a file outside of the repository. The log of the run names what leads to the file."
	if e.file != "" {
		f.Keys = []report.Key{{Key: string(footprint.File(e.file)), Mode: string(footprint.Read)}}
		f.Message += " The key names the file."
	} else {
		f.Message += " It names the file as well."
	}
	return f
}

// baseNotClear is the finding of a command whose base was named by a name
// that is not clear (config.ErrAmbiguous). Which commit is meant decides what
// is trusted, so no program chooses one: a person names it.
func baseNotClear() report.Finding {
	return report.Finding{
		Code: "BASE_NOT_CLEAR", Blocking: true, NextActions: askHuman(),
		Message: "The name of the base commit is not clear: it can stand for more than one commit of this clone, " +
			"or only a ref has it that is not the one that the name is for. Nothing was planned or applied. " +
			"Name the base in full, such as refs/remotes/origin/main, or by the whole ID of the commit, and fetch the branch first where the clone lacks it. " +
			"The log of the run says what the name can be.",
	}
}

// refusalBefore returns the finding for an error that refuses a command
// before it plans, if err is one of the two.
func refusalBefore(err error) (report.Finding, bool) {
	var settings settingsOfRepository
	switch {
	case errors.As(err, &settings):
		return settings.finding(), true
	case errors.Is(err, config.ErrAmbiguous):
		return baseNotClear(), true
	}
	return report.Finding{}, false
}

// Refused returns the report of plan, apply, rollback, or reconcile for an
// error that refused the command before it began: settings of AWS that a
// change can alter (CheckSettingsOfAWS), credentials of the coordinator that
// it can alter (CredentialsOfRepository), or a base whose name is not clear
// (config.ErrAmbiguous). The result is blocked, and the finding says what a
// person does. It is for the error of what is asked with the base of the
// command before a function of this package runs, as when the settings are
// read: an error of anything else that a name was given for is not for it.
// refused is false for every other error, and the report is empty then. The
// caller writes the error to the log, which has the names.
func Refused(command string, now time.Time, err error, log io.Writer) (out report.Report, refused bool) {
	defer finish(&out, log)
	f, refused := refusalBefore(err)
	if !refused {
		return report.Report{}, false
	}
	out = report.New(command, now)
	out.Result, out.Findings = report.Blocked, []report.Finding{f}
	return out, true
}

// refuseBase turns the error of a base whose name is not clear into the
// result of the report, as refuse does for a configuration. Any other error
// it returns.
func refuseBase(rep *report.Report, err error, logf func(string, ...any)) (refused bool, _ error) {
	if !errors.Is(err, config.ErrAmbiguous) {
		return false, err
	}
	logf("%v", err)
	rep.Result, rep.Findings = report.Blocked, []report.Finding{baseNotClear()}
	return true, nil
}
