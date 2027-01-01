//go:build !windows

// Package action holds the scripts of the GitHub Action. This tests install.sh
// with stand-ins for everything that reaches the network.
package action

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	repository    = "example/tfbraid"
	releaseCommit = "1111111111111111111111111111111111111111" // of v1.2.3, annotated
	tagObject     = "2222222222222222222222222222222222222222" // the tag v1.2.3 itself
	otherCommit   = "3333333333333333333333333333333333333333" // of v1.2.4, lightweight
	noRelease     = "4444444444444444444444444444444444444444" // of the tag nightly
	unknown       = "5555555555555555555555555555555555555555"

	tags = tagObject + "\trefs/tags/v1.2.3\n" +
		releaseCommit + "\trefs/tags/v1.2.3^{}\n" +
		otherCommit + "\trefs/tags/v1.2.4\n" +
		noRelease + "\trefs/tags/nightly\n" +
		noRelease + "\trefs/tags/v1.2.5-rc1\n" +
		releaseCommit + "\trefs/tags/v1\n"

	folder  = "tfbraid_1.2.3_linux_amd64"
	archive = folder + ".tar.gz"

	warning = "::warning title=tfbraid::"
)

// The stand-ins. Each records how it was called and whether it saw the token.
// git and curl print a workflow command, as a server might make them do.
const (
	fakeGit = `#!/usr/bin/env bash
echo "git token=${GH_TOKEN:-} $*" >>"$FAKE/calls"
echo "::error::from the server" >&2
[ ! -e "$FAKE/git-fails" ] || exit 128
cat "$FAKE/tags"
`
	fakeCurl = `#!/usr/bin/env bash
echo "curl token=${GH_TOKEN:-} $*" >>"$FAKE/calls"
echo "::error::from the server" >&2
while [ $# -gt 1 ]; do
  if [ "$1" = --output ]; then out=$2; fi
  shift
done
file="$FAKE/release/${1##*/}"
if [ -e "$file.fails" ]; then printf partial >"$out"; printf 000; exit 28; fi
if [ ! -e "$file" ]; then printf 404; exit 22; fi
cp "$file" "$out"
printf 200
`
	// Accepts the archive that was attested, for the commit it was built from.
	fakeGh = `#!/usr/bin/env bash
echo "gh token=${GH_TOKEN:-} $*" >>"$FAKE/calls"
echo "::error::from the server" >&2
[ "$1 $2" = "attestation verify" ] || exit 1
cmp -s "$3" "$FAKE/attested" || exit 1
if [ -e "$FAKE/kill" ]; then kill -KILL "$INSTALL_PID"; exit 0; fi
while [ $# -gt 1 ]; do
  if [ "$1" = --source-digest ]; then digest=$2; fi
  shift
done
[ "$digest" = "$(cat "$FAKE/attested-commit")" ]
`
)

// binary leaves a trace when it runs, and prints a version.
func binary(version string) string {
	return "#!/usr/bin/env bash\necho \"ran token=${GH_TOKEN:-} $*\" >>\"$FAKE/trace\"\necho tfbraid " + version + "\n"
}

type entry struct {
	name, content, link string
}

func tarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		header := &tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.content)), Typeflag: tar.TypeReg}
		if e.link != "" {
			header.Typeflag, header.Linkname = tar.TypeSymlink, e.link
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// runner is a machine with the release v1.2.3 within reach.
type runner struct {
	t               *testing.T
	fake, temp, bin string
	env             map[string]string
}

func newRunner(t *testing.T) *runner {
	t.Helper()
	root := t.TempDir()
	r := &runner{
		t:    t,
		fake: filepath.Join(root, "fake"),
		temp: filepath.Join(root, "temp"),
		bin:  filepath.Join(root, "bin"),
	}
	for _, dir := range []string{r.fake, filepath.Join(r.fake, "release"), r.temp, r.bin} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// PATH has the stand-ins and these tools and nothing else, so that the real
	// gh, curl, and git cannot be reached. Each directory of PATH keeps its
	// place: a tool can be a wrapper that calls the next one of its name.
	path := []string{r.bin}
	for i, dir := range filepath.SplitList(os.Getenv("PATH")) {
		tools := filepath.Join(root, fmt.Sprintf("tools%d", i))
		if err := os.Mkdir(tools, 0o755); err != nil {
			t.Fatal(err)
		}
		path = append(path, tools)
		for _, tool := range []string{"awk", "bash", "cat", "chmod", "cmp", "cp", "cut", "env", "gzip", "head", "mkdir",
			"mktemp", "mv", "od", "perl", "rm", "sha256sum", "shasum", "tar", "timeout", "tr"} {
			file, err := exec.LookPath(filepath.Join(dir, tool))
			if err != nil {
				continue
			}
			if err := os.Symlink(file, filepath.Join(tools, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.write(filepath.Join(r.bin, "git"), fakeGit)
	r.write(filepath.Join(r.bin, "curl"), fakeCurl)
	r.write(filepath.Join(r.bin, "gh"), fakeGh)
	r.write(filepath.Join(r.fake, "tags"), tags)
	r.write(filepath.Join(r.fake, "attested-commit"), releaseCommit)
	r.publish(tarGz(t, entry{name: folder + "/README.md", content: "x"}, entry{name: folder + "/tfbraid", content: binary("v1.2.3")}))
	r.env = map[string]string{
		"PATH":              strings.Join(path, string(filepath.ListSeparator)),
		"FAKE":              r.fake,
		"RUNNER_TEMP":       r.temp,
		"RUNNER_OS":         "Linux",
		"RUNNER_ARCH":       "X64",
		"GITHUB_OUTPUT":     filepath.Join(r.fake, "output"),
		"GITHUB_SERVER_URL": "https://github.com",
		"BIN_DIR":           filepath.Join(r.temp, "tfbraid-bin"),
		"ACTION_REPOSITORY": repository,
		"ACTION_REF":        releaseCommit,
		"GH_TOKEN":          "secret",
	}
	return r
}

func (r *runner) write(path, content string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

// publish makes content the archive of the release, with its checksum and
// attestation.
func (r *runner) publish(content []byte) {
	r.write(filepath.Join(r.fake, "release", archive), string(content))
	r.write(filepath.Join(r.fake, "attested"), string(content))
	r.checksum(content)
}

func (r *runner) checksum(content []byte) {
	r.write(filepath.Join(r.fake, "release", "checksums.txt"),
		fmt.Sprintf("%064d  tfbraid_1.2.3_linux_arm64.tar.gz\n%x  %s\n", 0, sha256.Sum256(content), archive))
}

func (r *runner) read(path string) string {
	r.t.Helper()
	content, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	return string(content)
}

func (r *runner) calls() string { return r.read(filepath.Join(r.fake, "calls")) }
func (r *runner) trace() string { return r.read(filepath.Join(r.fake, "trace")) }

func (r *runner) install() (string, error) {
	r.t.Helper()
	script, err := filepath.Abs("install.sh")
	if err != nil {
		r.t.Fatal(err)
	}
	// go test sees that a cached result is out of date only by the files that
	// this process looks at.
	if _, err := os.Stat(script); err != nil {
		r.t.Fatal(err)
	}
	// The process keeps its ID over exec, so that a stand-in can kill it.
	cmd := exec.Command("bash", "-c", `INSTALL_PID=$$ exec "$0"`, script)
	cmd.Dir = r.t.TempDir()
	for name, value := range r.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, err := cmd.CombinedOutput()
	if entries, _ := os.ReadDir(cmd.Dir); len(entries) != 0 {
		r.t.Errorf("the script wrote into the directory it was started in: %v", entries)
	}
	return string(out), err
}

// obeyed returns what the runner would take for workflow commands.
func obeyed(out string) []string {
	var commands []string
	stopped := ""
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch {
		case stopped != "":
			if line == "::"+stopped+"::" {
				stopped = ""
			}
		case strings.HasPrefix(line, "::stop-commands::"):
			stopped = strings.TrimPrefix(line, "::stop-commands::")
		case strings.HasPrefix(line, "::"):
			commands = append(commands, line)
		}
	}
	return commands
}

func (r *runner) mustInstall() string {
	r.t.Helper()
	out, err := r.install()
	if err != nil {
		r.t.Fatalf("install.sh: %v\n%s", err, out)
	}
	path := filepath.Join(r.env["BIN_DIR"], "tfbraid")
	if got := r.read(path); got != binary("v1.2.3") {
		r.t.Fatalf("installed %q\n%s", got, out)
	}
	if info, err := os.Stat(path); err != nil || info.Mode()&0o111 == 0 {
		r.t.Errorf("the binary is not executable: %v %v", info, err)
	}
	if got := r.read(r.env["GITHUB_OUTPUT"]); got != "installed=true\n" {
		r.t.Errorf("output %q", got)
	}
	if got := r.trace(); got != "ran token= version\n" {
		r.t.Errorf("the binary ran as %q, want once, for its version and without the token", got)
	}
	if got := obeyed(out); len(got) != 0 {
		r.t.Errorf("workflow commands %q", got)
	}
	r.onlyLeft("tfbraid-bin")
	return out
}

// mustRefuse checks that nothing was installed, nothing was left, and nothing
// of the archive ran.
func (r *runner) mustRefuse() string {
	r.t.Helper()
	out, err := r.install()
	if err != nil {
		r.t.Fatalf("the step must not fail: %v\n%s", err, out)
	}
	if got := r.read(r.env["GITHUB_OUTPUT"]); got != "" {
		r.t.Errorf("output %q", got)
	}
	r.onlyLeft()
	return out
}

func (r *runner) onlyLeft(want ...string) {
	r.t.Helper()
	entries, err := os.ReadDir(r.temp)
	if err != nil {
		r.t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, want) {
		r.t.Errorf("RUNNER_TEMP has %q, want %q", got, want)
	}
}

func TestInstallRelease(t *testing.T) {
	t.Parallel()
	for name, ref := range map[string]string{
		"commit":                 releaseCommit,
		"release tag":            "v1.2.3",
		"other tag of a release": "v1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(t)
			r.env["ACTION_REF"] = ref
			r.mustInstall()

			var gh string
			for line := range strings.Lines(r.calls()) {
				if strings.HasPrefix(line, "gh ") {
					gh = strings.TrimSpace(line)
				} else if !strings.Contains(line, " token= ") {
					t.Errorf("the token went to %q", line)
				}
			}
			for _, want := range []string{
				"token=secret attestation verify ",
				" --hostname github.com ",
				" --repo " + repository + " ",
				" --signer-workflow " + repository + "/.github/workflows/release.yml ",
				" --source-digest " + releaseCommit + " ",
				" --source-ref refs/tags/v1.2.3 ",
				" --deny-self-hosted-runners ",
			} {
				if !strings.Contains(gh+" ", want) {
					t.Errorf("gh was called as %q, without %q", gh, want)
				}
			}
			if want := "https://github.com/" + repository + "/releases/download/v1.2.3/" + archive + "\n"; !strings.Contains(r.calls(), want) {
				t.Errorf("no download of %q in\n%s", want, r.calls())
			}
		})
	}
}

// macOS has no timeout, and may have no sha256sum.
func TestInstallWithoutGNUTools(t *testing.T) {
	t.Parallel()
	r := newRunner(t)
	for _, dir := range filepath.SplitList(r.env["PATH"]) {
		os.Remove(filepath.Join(dir, "timeout"))
		os.Remove(filepath.Join(dir, "sha256sum"))
	}
	if _, err := exec.LookPath("shasum"); err != nil {
		t.Skip("no shasum on this machine")
	}
	r.mustInstall()
}

func TestInstallAsksForTheArchiveOfTheRunner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ os, arch, want string }{
		{"Linux", "X64", "tfbraid_1.2.3_linux_amd64.tar.gz"},
		{"Linux", "ARM64", "tfbraid_1.2.3_linux_arm64.tar.gz"},
		{"macOS", "X64", "tfbraid_1.2.3_darwin_amd64.tar.gz"},
		{"macOS", "ARM64", "tfbraid_1.2.3_darwin_arm64.tar.gz"},
	} {
		r := newRunner(t)
		r.env["RUNNER_OS"], r.env["RUNNER_ARCH"] = test.os, test.arch
		if _, err := r.install(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(r.calls(), "/v1.2.3/"+test.want+"\n") {
			t.Errorf("%s %s: no download of %s in\n%s", test.os, test.arch, test.want, r.calls())
		}
	}
}

// Without a release for the runner and the commit, the script says so in a
// plain line and downloads nothing.
func TestInstallNoRelease(t *testing.T) {
	t.Parallel()
	tests := map[string]map[string]string{
		"commit without a release":    {"ACTION_REF": noRelease},
		"commit without a tag":        {"ACTION_REF": unknown},
		"the tag object is no commit": {"ACTION_REF": tagObject},
		"tag that is no release":      {"ACTION_REF": "nightly"},
		"branch":                      {"ACTION_REF": "main"},
		"part of a tag":               {"ACTION_REF": "v1.2"},
		"pattern":                     {"ACTION_REF": "v1.2.*"},
		"short commit":                {"ACTION_REF": releaseCommit[:12]},
		"local action":                {"ACTION_REF": "", "ACTION_REPOSITORY": ""},
		"empty ref":                   {"ACTION_REF": ""},
		"name of another form":        {"ACTION_REPOSITORY": "example/tfbraid/../other"},
		"another server":              {"GITHUB_SERVER_URL": "https://github.example.com"},
		"Windows":                     {"RUNNER_OS": "Windows"},
		"another architecture":        {"RUNNER_ARCH": "ARM"},
	}
	for name, env := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(t)
			for k, v := range env {
				r.env[k] = v
			}
			out := r.mustRefuse()
			if !strings.Contains(out, "building from source") || len(obeyed(out)) != 0 {
				t.Errorf("want one plain line, got\n%s", out)
			}
			// By the start of a line: a name that mktemp made can have "gh " or
			// "curl" in it, and the calls of git name such a directory.
			for _, line := range strings.Split(r.calls(), "\n") {
				if strings.HasPrefix(line, "curl") || strings.HasPrefix(line, "gh ") {
					t.Errorf("calls\n%s", r.calls())
				}
			}
			if got := r.trace(); got != "" {
				t.Errorf("the binary ran: %q", got)
			}
		})
	}

	t.Run("tag without a published release", func(t *testing.T) {
		t.Parallel()
		r := newRunner(t)
		r.env["ACTION_REF"] = otherCommit
		if err := os.Remove(filepath.Join(r.fake, "release", "checksums.txt")); err != nil {
			t.Fatal(err)
		}
		if out := r.mustRefuse(); !strings.Contains(out, "the tag v1.2.4 has no release") || len(obeyed(out)) != 0 {
			t.Errorf("want one plain line, got\n%s", out)
		}
	})
}

func TestInstallRefuses(t *testing.T) {
	t.Parallel()
	good := entry{name: folder + "/tfbraid", content: binary("v1.2.3")}
	tests := map[string]struct {
		change func(*runner)
		step   string
		runs   bool // whether the attested binary may have run
	}{
		"tags cannot be read": {
			change: func(r *runner) { r.write(filepath.Join(r.fake, "git-fails"), "") },
			step:   "its tags could not be read",
		},
		"no gh": {
			change: func(r *runner) { os.Remove(filepath.Join(r.bin, "gh")) },
			step:   "gh is not installed",
		},
		"no curl": {
			change: func(r *runner) { os.Remove(filepath.Join(r.bin, "curl")) },
			step:   "checksums.txt could not be downloaded",
		},
		"checksums cannot be downloaded": {
			change: func(r *runner) { r.write(filepath.Join(r.fake, "release", "checksums.txt.fails"), "") },
			step:   "checksums.txt could not be downloaded",
		},
		"download breaks off": {
			change: func(r *runner) { r.write(filepath.Join(r.fake, "release", archive+".fails"), "") },
			step:   "the archive could not be downloaded",
		},
		"archive is missing": {
			change: func(r *runner) { os.Remove(filepath.Join(r.fake, "release", archive)) },
			step:   "the archive could not be downloaded",
		},
		"wrong checksum": {
			change: func(r *runner) { r.checksum([]byte("something else")) },
			step:   "the checksum of the archive is wrong",
		},
		"no checksum": {
			change: func(r *runner) { r.write(filepath.Join(r.fake, "release", "checksums.txt"), "") },
			step:   "checksums.txt does not name the archive",
		},
		"archive and checksums replaced": {
			change: func(r *runner) {
				evil := tarGz(r.t, good, entry{name: "more", content: "x"})
				r.write(filepath.Join(r.fake, "release", archive), string(evil))
				r.checksum(evil)
			},
			step: "the attestation of the archive could not be verified",
		},
		"built from another commit": {
			change: func(r *runner) { r.write(filepath.Join(r.fake, "attested-commit"), otherCommit) },
			step:   "the attestation of the archive could not be verified",
		},
		"tag moved to the pinned commit": {
			change: func(r *runner) {
				r.write(filepath.Join(r.fake, "tags"), unknown+"\trefs/tags/v1.2.3\n")
				r.env["ACTION_REF"] = unknown
			},
			step: "the attestation of the archive could not be verified",
		},
		"no binary in the archive": {
			change: func(r *runner) { r.publish(tarGz(r.t, entry{name: folder + "/README.md", content: "x"})) },
			step:   "the archive has no binary",
		},
		"binary elsewhere in the archive": {
			change: func(r *runner) { r.publish(tarGz(r.t, entry{name: "tfbraid", content: binary("v1.2.3")})) },
			step:   "the archive has no binary",
		},
		"empty binary": {
			change: func(r *runner) { r.publish(tarGz(r.t, entry{name: good.name})) },
			step:   "the archive has no binary",
		},
		"binary is a link": {
			change: func(r *runner) {
				r.publish(tarGz(r.t, entry{name: good.name, link: filepath.Join(r.bin, "git")}))
			},
			step: "the archive has no binary",
		},
		"not an archive": {
			change: func(r *runner) { r.publish([]byte("x")) },
			step:   "the archive has no binary",
		},
		"another version": {
			change: func(r *runner) {
				r.publish(tarGz(r.t, entry{name: good.name, content: binary("v1.2.4")}))
			},
			step: "the binary does not say that it is of this release",
			runs: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(t)
			test.change(r)
			out := r.mustRefuse()
			got := obeyed(out)
			if len(got) != 1 || !strings.HasPrefix(got[0], warning) || !strings.Contains(got[0], test.step) {
				t.Errorf("want one warning with %q, got %q from\n%s", test.step, got, out)
			}
			if ran := r.trace() != ""; ran != test.runs {
				t.Errorf("binary ran: %v, want %v", ran, test.runs)
			}
		})
	}
}

// An entry that points outside is never unpacked, whatever else is right.
func TestInstallUnpacksOnlyTheBinary(t *testing.T) {
	t.Parallel()
	r := newRunner(t)
	absolute := filepath.Join(r.fake, "absolute")
	r.publish(tarGz(t,
		entry{name: "../../escaped", content: "x"},
		entry{name: absolute, content: "x"},
		entry{name: folder + "/tfbraid", content: binary("v1.2.3")},
	))
	r.mustInstall() // nothing else is left in RUNNER_TEMP
	for _, path := range []string{absolute, filepath.Join(filepath.Dir(r.temp), "escaped")} {
		if _, err := os.Lstat(path); err == nil {
			t.Errorf("%s was unpacked", path)
		}
	}
}

// A script that is killed while it verifies leaves nothing where the action
// looks for a binary, and the next run is not disturbed by what is left.
func TestInstallKilled(t *testing.T) {
	t.Parallel()
	r := newRunner(t)
	kill := filepath.Join(r.fake, "kill")
	r.write(kill, "")
	if out, err := r.install(); err == nil {
		t.Fatalf("the script was not killed:\n%s", out)
	}
	if _, err := os.Lstat(r.env["BIN_DIR"]); err == nil {
		t.Error("something is where the action looks for a binary")
	}
	if got := r.trace() + r.read(r.env["GITHUB_OUTPUT"]); got != "" {
		t.Errorf("trace and output %q", got)
	}

	if err := os.Remove(kill); err != nil {
		t.Fatal(err)
	}
	if out, err := r.install(); err != nil || r.read(filepath.Join(r.env["BIN_DIR"], "tfbraid")) == "" {
		t.Errorf("the next run installed nothing: %v\n%s", err, out)
	}
}
