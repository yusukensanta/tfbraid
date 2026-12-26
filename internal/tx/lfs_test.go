package tx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// lfsVersion is how a pointer of Git LFS begins.
const lfsVersion = "version https://git-lfs.github.com/spec/v1\n"

func TestLFSPointerRead(t *testing.T) {
	const pointer = lfsVersion + "oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\nsize 12345\n"
	checkout := func(t *testing.T, config string, files map[string]string) (string, discover.Config) {
		t.Helper()
		dir := t.TempDir()
		files["env/main.tf"] = config
		for name, content := range files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := discover.Load(dir, "env", false)
		if err != nil {
			t.Fatal(err)
		}
		return dir, cfg
	}
	tests := []struct {
		name, config, want string
		files              map[string]string
	}{
		{"read by a resource", `resource "t" "a" { x = filebase64sha256("${path.module}/app.zip") }`, "env/app.zip",
			map[string]string{"env/app.zip": pointer}},
		{"read through a local", "locals {\n  body = file(\"../shared/big.txt\")\n}", "shared/big.txt",
			map[string]string{"shared/big.txt": pointer}},
		{"in a directory that is listed", `resource "t" "a" { x = fileset("${path.module}/assets", "*") }`, "env/assets/logo.png",
			map[string]string{"env/assets/logo.png": pointer, "env/assets/a.txt": "plain"}},
		{"kept in LFS but not read", `resource "t" "a" { x = file("${path.module}/small.txt") }`, "",
			map[string]string{"env/small.txt": "plain", "env/video.mp4": pointer, "docs/image.png": pointer}},
		{"a file that only mentions LFS", `resource "t" "a" { x = file("${path.module}/notes.txt") }`, "",
			map[string]string{"env/notes.txt": "see " + lfsVersion}},
		{"a path that is computed", `resource "t" "a" { x = file(var.name) }`, "", map[string]string{"env/app.zip": pointer}},
		{"a file that is missing", `resource "t" "a" { x = file("${path.module}/none.txt") }`, "", map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, cfg := checkout(t, tt.config, tt.files)
			if got := lfsPointerRead(dir, cfg); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
