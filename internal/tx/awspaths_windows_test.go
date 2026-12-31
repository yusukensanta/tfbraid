package tx

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The forms of a path where a drive has a letter. One with the drive and
// from its top, or with a server and a share, is whole. One from the top of
// the drive is on the drive of the reader, and one with a drive alone is in
// the directory that the reader has there, which is not told.
func TestPathsWithADrive(t *testing.T) {
	const dir = `C:\work\repo\root`
	for name, want := range map[string]string{
		`C:\ci\token`: `C:\ci\token`, `C:/ci/token`: `C:/ci/token`, `\\server\share\token`: `\\server\share\token`,
		`\ci\token`: `C:\ci\token`, `/ci/token`: `C:/ci/token`,
		`ci\token`: dir + `\ci\token`, `.\token`: dir + `\.\token`, `..\token`: dir + `\..\token`, `token`: dir + `\token`,
		`c:token`: dir + `\token`, `D:token`: "", `D:ci\token`: "",
	} {
		got, ok := from(dir, name)
		if got != want || ok != (want != "") {
			t.Errorf("%s: %q %v, want %q", name, got, ok, want)
		}
	}
	for name, is := range map[string]bool{`C:\ci\token`: true, `\\server\share\token`: true, `\ci\token`: true, `ci\token`: true, "": true, `C:token`: false, `D:ci\token`: false} {
		if err := told(name, "the variable AWS_CA_BUNDLE"); (err == nil) != is {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPathsOfCommandWithADrive(t *testing.T) {
	for command, want := range map[string][]string{
		`helper.exe /C x`:                         nil,
		`C:\bin\helper.exe --json`:                {`C:\bin\helper.exe`},
		`"C:\Program Files\h\helper.exe" a\b`:     {`C:\Program Files\h\helper.exe`, `a\b`},
		`.\helper.exe`:                            {`.\helper.exe`},
		`bin\helper.exe`:                          {`bin\helper.exe`},
		`C:helper.exe`:                            {`C:helper.exe`},
		`helper.exe arn:aws:iam::1:role/r`:        nil,
		`helper.exe %USERPROFILE%\x --file=C:a\b`: {`C:a\b`},
	} {
		if got := pathsOfCommand(command); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", command, got, want)
		}
	}
}

// The command of a credential_process where paths have drives, while another
// commit than the base is checked out: the backslash is part of a path, a
// name between double quotes can have parentheses, and a program without a
// directory is one of the directory that the command runs in, with an ending
// of PATHEXT.
func TestACommandWithADriveWhileAnotherCommitIsCheckedOut(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, name := range []string{filepath.Join(top, "helper.bat"), filepath.Join(top, "lib.cmd"), filepath.Join(outside, "creds.exe")} {
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", outside)
	t.Setenv("PATHEXT", "")
	lead := func(name string) []string {
		if path, ok := from(top, name); ok && name != "" {
			return []string{path}
		}
		return nil
	}
	const names, unread = "a file or a directory of the repository or in the checkout", "cannot be read for the files that it runs"
	for command, want := range map[string]string{
		`helper --json`:                             names,
		`.\helper.bat`:                              names,
		`creds.exe --config=lib.cmd`:                names,
		`"` + filepath.Join(top, "lib.cmd") + `" x`: names,
		`creds.exe %USERPROFILE%\x`:                 unread,
		`creds.exe a ^& b`:                          unread,
		`creds.exe (x)`:                             unread,
		`cmd /C creds.exe`:                          unread,
		`C:\Windows\System32\cmd.exe /C creds.exe`:  unread,
		`powershell -File x.ps1`:                    unread,
		`creds.exe --json`:                          "",
		`creds --json`:                              "",
		`"C:\Program Files (x86)\h\creds.exe" a\b`:  "",
		`C:\PROGRA~1\h\creds.exe /C x`:              "",
	} {
		err := commandOutsideOfCheckout(top, command, "the setting credential_process of a file with settings of AWS", lead)
		if (err != nil) != (want != "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q: %v", command, want, err)
		}
	}
}
