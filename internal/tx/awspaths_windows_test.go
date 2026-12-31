package tx

import (
	"slices"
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
