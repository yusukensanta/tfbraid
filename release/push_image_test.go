//go:build !windows

package release

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A stand-in for skopeo, which is all of push-image.sh that reaches a
// registry. It records every call, prints $FAKE/index for the archive, and
// names as pushed what $FAKE/pushed has, or else the digest of that index.
const fakeSkopeo = `#!/usr/bin/env bash
echo "skopeo $*" >>"$FAKE/calls"
case "$1" in
  inspect) cat "$FAKE/index" ;;
  copy)
    [ ! -e "$FAKE/copy-fails" ] || exit 1
    while [ $# -gt 0 ]; do
      if [ "$1" = --digestfile ]; then
        if [ -e "$FAKE/pushed" ]; then cat "$FAKE/pushed" >"$2"; else echo "sha256:$(sha256sum <"$FAKE/index" | cut -d' ' -f1)" >"$2"; fi
      fi
      shift
    done ;;
  *) echo "unexpected call" >&2; exit 1 ;;
esac
`

const index = `{"schemaVersion":2,"manifests":[]}`

// pushImage runs push-image.sh and returns what it printed, whether it
// succeeded, and the calls of skopeo that copied.
func pushImage(t *testing.T, env []string, prepare func(fake string), args ...string) (out string, ok bool, copies []string) {
	t.Helper()
	fake, bin := t.TempDir(), t.TempDir()
	for path, content := range map[string]string{
		filepath.Join(bin, "skopeo"):  fakeSkopeo,
		filepath.Join(fake, "index"):  index,
		filepath.Join(fake, "an.tar"): "an archive",
	} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if prepare != nil {
		prepare(fake)
	}
	for i, arg := range args {
		args[i] = strings.ReplaceAll(arg, "ARCHIVE", filepath.Join(fake, "an.tar"))
	}
	cmd := exec.Command("bash", append([]string{"push-image.sh"}, args...)...)
	cmd.Env = append(append(os.Environ(), "FAKE="+fake, "PATH="+bin+":"+os.Getenv("PATH")), env...)
	printed, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(fake, "calls"))
	for line := range strings.Lines(string(calls)) {
		if strings.HasPrefix(line, "skopeo copy ") {
			copies = append(copies, strings.ReplaceAll(strings.TrimSpace(line), filepath.Join(fake, "an.tar"), "ARCHIVE"))
		}
	}
	return string(printed), err == nil, copies
}

func digestOf(text string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(text)))
}

// Every tag gets all of the archive, unchanged, in the order given.
func TestPushImage(t *testing.T) {
	built := digestOf(index)
	out, ok, copies := pushImage(t, nil, nil, "ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1", "0.2", "latest")
	if !ok || len(copies) != 3 {
		t.Fatalf("ok=%v, copies %q\n%s", ok, copies, out)
	}
	for i, tag := range []string{"0.2.1", "0.2", "latest"} {
		if !strings.HasPrefix(copies[i], "skopeo copy --all --preserve-digests --digestfile ") ||
			!strings.HasSuffix(copies[i], " oci-archive:ARCHIVE docker://ghcr.io/example/tfbraid:"+tag) {
			t.Errorf("the copy for %s is %q", tag, copies[i])
		}
		if strings.Contains(copies[i], "tls-verify") {
			t.Errorf("the copy for %s does without TLS: %q", tag, copies[i])
		}
		if !strings.Contains(out, "ghcr.io/example/tfbraid:"+tag+" is "+built) {
			t.Errorf("nothing about %s in\n%s", tag, out)
		}
	}
}

// Only where the workflow tries it, with a registry of the job.
func TestPushImageWithoutTLS(t *testing.T) {
	out, ok, copies := pushImage(t, []string{"PUSH_PLAIN=1"}, nil, "ARCHIVE", digestOf(index), "127.0.0.1:5000/tfbraid", "rehearsal")
	if !ok || len(copies) != 1 || !strings.Contains(copies[0], " --dest-tls-verify=false oci-archive:ARCHIVE docker://127.0.0.1:5000/tfbraid:rehearsal") {
		t.Errorf("ok=%v, copies %q\n%s", ok, copies, out)
	}
}

func TestPushImageRefuses(t *testing.T) {
	built := digestOf(index)
	for name, c := range map[string]struct {
		args    []string
		prepare func(fake string)
		copies  int
		want    string
	}{
		"another archive":     {[]string{"ARCHIVE", digestOf("another"), "ghcr.io/example/tfbraid", "0.2.1", "latest"}, nil, 0, "nothing is pushed"},
		"an archive not read": {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1"}, func(fake string) { os.WriteFile(filepath.Join(fake, "index"), nil, 0o600) }, 0, "nothing is pushed"},
		"pushed as another": {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1", "latest"}, func(fake string) {
			os.WriteFile(filepath.Join(fake, "pushed"), []byte(digestOf("another")+"\n"), 0o600)
		}, 1, "ghcr.io/example/tfbraid:0.2.1 is " + digestOf("another") + " now"},
		"a copy that fails": {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1", "latest"}, func(fake string) { os.WriteFile(filepath.Join(fake, "copy-fails"), nil, 0o600) }, 1, ""},
		"no archive":        {[]string{"nowhere.tar", built, "ghcr.io/example/tfbraid", "0.2.1"}, nil, 0, "cannot read the archive"},
		"no digest":         {[]string{"ARCHIVE", "", "ghcr.io/example/tfbraid", "0.2.1"}, nil, 0, "is not a digest"},
		"a short digest":    {[]string{"ARCHIVE", "sha256:abc", "ghcr.io/example/tfbraid", "0.2.1"}, nil, 0, "is not a digest"},
		"no tag":            {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid"}, nil, 0, "usage"},
		"an empty tag":      {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1", ""}, nil, 0, "is not a tag"},
		"two tags in one":   {[]string{"ARCHIVE", built, "ghcr.io/example/tfbraid", "0.2.1 latest"}, nil, 0, "is not a tag"},
	} {
		t.Run(name, func(t *testing.T) {
			out, ok, copies := pushImage(t, nil, c.prepare, c.args...)
			if ok || len(copies) != c.copies || !strings.Contains(out, c.want) {
				t.Errorf("ok=%v, copies %q, want %d and %q in\n%s", ok, copies, c.copies, c.want, out)
			}
		})
	}
}
