package tx

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// lfsPointerSize is what a pointer file of Git LFS is shorter than.
const lfsPointerSize = 1024

// lfsVersions are the first lines that Git LFS takes for that of a pointer.
var lfsVersions = []string{
	"version https://git-lfs.github.com/spec/v1",
	"version https://hawser.github.com/spec/v1",
	"version http://git-media.io/v/2",
}

// pointerLeft is what is wrong with a pointer in a checkout.
const pointerLeft = "a file that Git LFS keeps and whose content is not there, only its pointer " +
	"(Git LFS is not set up where tfbraid runs: git lfs install; or the settings there leave the content out: " +
	"GIT_LFS_SKIP_SMUDGE, --skip, lfs.fetchexclude; or .gitattributes of the commit does not name the file)"

// lfsPointerRead returns a file that the configuration reads and that is a
// pointer file of Git LFS in the checkout, or "".
//
// The files of a commit are no pointers any more when they are written
// (filters). What can still be one is an input, a file that git does not track
// and that was copied from the work tree. Paths that cannot be told without
// evaluating the configuration are not checked.
func lfsPointerRead(checkout string, cfg discover.Config) string {
	var read []string
	var collect func(sym *discover.Symbol)
	collect = func(sym *discover.Symbol) {
		for _, f := range sym.Files {
			if f != "" {
				read = append(read, f)
			}
		}
		for _, arg := range sym.Args {
			collect(arg)
		}
	}
	for _, module := range cfg {
		for _, sym := range module.Symbols {
			collect(sym)
		}
	}
	slices.Sort(read)
	for _, name := range slices.Compact(read) {
		found := ""
		// A path can be a directory, as for fileset.
		filepath.WalkDir(filepath.Join(checkout, filepath.FromSlash(name)), func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil // missing, a directory, or a link: nothing to check
			}
			if hasLFSPointer(path) {
				found, _ = filepath.Rel(checkout, path)
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			return filepath.ToSlash(found)
		}
	}
	return ""
}

func hasLFSPointer(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, lfsPointerSize)
	n, _ := io.ReadFull(f, start)
	return isLFSPointer(start[:n])
}

// isLFSPointer reports whether a file that begins with start is a pointer. Git
// LFS overlooks blanks before the first line and at its end.
func isLFSPointer(start []byte) bool {
	line, _, _ := strings.Cut(strings.TrimSpace(string(start)), "\n")
	return slices.Contains(lfsVersions, strings.TrimSpace(line))
}
