package tx

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/yusukensanta/tfbraid/internal/discover"
)

// lfsPointer is how every pointer file of Git LFS begins.
const lfsPointer = "version https://git-lfs.github.com/spec/v1\n"

// lfsPointerRead returns a file that the configuration reads and that is a
// pointer file of Git LFS in the checkout, or "".
//
// A checkout has files as git stores them, so a file kept in Git LFS is there
// as a small pointer. Most such files do not matter to a plan. One that the
// configuration reads does: the plan would be made from the pointer, wrong and
// with no sign of it. Paths that cannot be told without evaluating the
// configuration are not checked.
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
			if isLFSPointer(path) {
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

func isLFSPointer(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, len(lfsPointer))
	n, _ := io.ReadFull(f, start)
	return string(start[:n]) == lfsPointer
}
