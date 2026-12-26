// Package regular reads files at places where someone else may have put
// something in their stead.
//
// An engine runs code of the change that it plans or applies, and that code
// can leave anything under the names that tfbraid reads afterwards in a
// private workspace (DESIGN.md 13.7): a link to a file elsewhere, or a pipe,
// from which reading never ends. What is refused here is refused by looking
// at what was opened, never by looking at a name first and opening it then.
package regular

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ErrNot is the error for anything but a regular file, and for a file that a
// link leads to where links are not followed.
var ErrNot = errors.New("not a regular file in its own place, but a link, a directory, a pipe, or the like")

func not(name string) error { return &fs.PathError{Op: "open", Path: name, Err: ErrNot} }

// Open opens the regular file name, with slashes, below dir. Neither the file
// nor a directory on the way to it may be a link, one that stays below dir
// included. A file that is not there is fs.ErrNotExist.
func Open(dir *os.Root, name string) (*os.File, error) {
	parent, file := path.Split(path.Clean(name))
	at := dir
	defer func() {
		if at != dir {
			at.Close()
		}
	}()
	for _, part := range strings.Split(parent, "/") {
		if part == "" {
			continue
		}
		entry, err := at.Lstat(part)
		if err != nil {
			return nil, err
		}
		if !entry.IsDir() {
			return nil, not(name)
		}
		next, err := at.OpenRoot(part)
		if err != nil {
			return nil, err
		}
		if at != dir {
			at.Close()
		}
		at = next
		opened, err := at.Stat(".")
		if err != nil {
			return nil, err
		}
		if !os.SameFile(entry, opened) {
			return nil, not(name)
		}
	}
	entry, err := at.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, not(name)
	}
	f, err := Followed(at, file)
	if err != nil {
		return nil, err
	}
	// What was opened is what stood under the name itself. If a link took its
	// place in between, this is another file.
	if opened, err := f.Stat(); err != nil || !os.SameFile(entry, opened) {
		f.Close()
		return nil, errors.Join(err, not(name))
	}
	return f, nil
}

// Followed opens the regular file that name leads to, through links that stay
// below dir. It is for the files of a commit, which may be links.
func Followed(dir *os.Root, name string) (*os.File, error) {
	// Opening a pipe would wait for someone who writes to it.
	f, err := dir.OpenFile(filepath.FromSlash(name), os.O_RDONLY|noWait, 0)
	return checked(f, err, name)
}

// FollowedPath is Followed for a path, whose links may lead anywhere.
func FollowedPath(name string) (*os.File, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|noWait, 0)
	return checked(f, err, name)
}

func checked(f *os.File, err error, name string) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = not(name)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Read is the content of the file that Open opens.
func Read(dir *os.Root, name string) ([]byte, error) { return all(Open(dir, name)) }

// ReadBelow is Read for a directory that is given by its path, which itself
// may go through links.
func ReadBelow(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return Read(root, name)
}

// ReadPath is the content of the file that FollowedPath opens.
func ReadPath(name string) ([]byte, error) { return all(FollowedPath(name)) }

func all(f *os.File, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}
