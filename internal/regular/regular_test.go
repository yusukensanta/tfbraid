//go:build unix

package regular

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// What a change can leave under a name that tfbraid reads, and what each way
// of reading says to it. Nothing of it may take time.
func TestWhatIsRead(t *testing.T) {
	const own, elsewhere = "own", "elsewhere"
	for name, tt := range map[string]struct {
		file                   string
		make                   func(dir, outside string) error
		strict, below, anyPath string // what is read; empty for a refusal
	}{
		"a file": {"a/b/f", func(dir, _ string) error { return os.WriteFile(dir+"/a/b/f", []byte(own), 0o600) }, own, own, own},
		"a link to a file outside": {"a/b/f", func(dir, out string) error {
			return os.Symlink(out+"/f", dir+"/a/b/f")
		}, "", "", elsewhere},
		"a link to a file beside it": {"a/b/f", func(dir, _ string) error {
			return errors.Join(os.WriteFile(dir+"/a/b/g", []byte(own), 0o600), os.Symlink("g", dir+"/a/b/f"))
		}, "", own, own},
		"the directory is a link to outside": {"a/b/f", func(dir, out string) error {
			return errors.Join(os.Remove(dir+"/a/b"), os.Symlink(out, dir+"/a/b"))
		}, "", "", elsewhere},
		"a directory above is a link that stays inside": {"a/b/f", func(dir, _ string) error {
			return errors.Join(os.WriteFile(dir+"/a/b/f", []byte(own), 0o600), os.Rename(dir+"/a", dir+"/z"), os.Symlink("z", dir+"/a"))
		}, "", own, own},
		"a pipe": {"a/b/f", func(dir, _ string) error { return syscall.Mkfifo(dir+"/a/b/f", 0o600) }, "", "", ""},
		"a link to a pipe": {"a/b/f", func(dir, _ string) error {
			return errors.Join(syscall.Mkfifo(dir+"/p", 0o600), os.Symlink("../../p", dir+"/a/b/f"))
		}, "", "", ""},
		"a link to a device without an end": {"a/b/f", func(dir, _ string) error {
			return os.Symlink("/dev/zero", dir+"/a/b/f")
		}, "", "", ""},
		"a directory": {"a/b/f", func(dir, _ string) error { return os.Mkdir(dir+"/a/b/f", 0o700) }, "", "", ""},
		"a file in the place of a directory": {"a/b/f", func(dir, _ string) error {
			return errors.Join(os.Remove(dir+"/a/b"), os.WriteFile(dir+"/a/b", nil, 0o600))
		}, "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			if err := errors.Join(os.MkdirAll(dir+"/a/b", 0o700), os.WriteFile(outside+"/f", []byte(elsewhere), 0o600), tt.make(dir, outside)); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				check := func(way, want string, data []byte, err error) {
					if string(data) != want || (err == nil) != (want != "") {
						t.Errorf("%s: read %q, %v; want %q", way, data, err, want)
					}
				}
				data, err := ReadBelow(dir, tt.file)
				check("Read", tt.strict, data, err)
				if errors.Is(err, fs.ErrNotExist) {
					t.Errorf("Read says that nothing is there: %v", err)
				}
				root, err := os.OpenRoot(dir)
				if err != nil {
					t.Error(err)
					return
				}
				defer root.Close()
				data, err = all(Followed(root, tt.file))
				check("Followed", tt.below, data, err)
				data, err = ReadPath(filepath.Join(dir, tt.file))
				check("ReadPath", tt.anyPath, data, err)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("reading does not end")
			}
		})
	}
}

func TestNothingThere(t *testing.T) {
	for _, name := range []string{"f", "a/f"} {
		if _, err := ReadBelow(t.TempDir(), name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whatever stands under the name changes all the time: what is read is the
// file or nothing, and never what a link leads to.
func TestReadWhileTheNameChanges(t *testing.T) {
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "f")
	os.WriteFile(outside, []byte("elsewhere"), 0o600)
	os.WriteFile(dir+"/own", []byte("own"), 0o600)
	os.Symlink(outside, dir+"/link")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			for _, from := range []string{"own", "link"} {
				os.Remove(dir + "/next")
				if from == "own" {
					os.Link(dir+"/own", dir+"/next")
				} else {
					os.Symlink(outside, dir+"/next")
				}
				os.Rename(dir+"/next", dir+"/f")
			}
		}
	}()
	read := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		data, err := ReadBelow(dir, "f")
		if err == nil && string(data) != "own" {
			t.Fatalf("read %q", data)
		}
		if err == nil {
			read++
		}
	}
	close(stop)
	<-stopped
	if read == 0 {
		t.Error("the file was never read, so this showed nothing")
	}
}
