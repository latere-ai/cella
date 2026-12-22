// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package hostfile

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	driver "latere.ai/x/cella/runtime"
)

// maxLinks is how many links in a row are followed, as a kernel bounds them.
const maxLinks = 40

// Staged is a write's body on its way to its name. File takes the body,
// Commit puts it in place by a rename inside one directory, and Drop leaves
// the name as it was unless the body is in place already.
type Staged struct {
	File *os.File

	dir        *os.Root
	owned      bool // dir was opened for this write and ends with it
	temp, name string
	committed  bool
}

// Stage opens the file a write of rel below root is staged in, beside where
// the write lands. That is the name itself, or, where the name is a symbolic
// link, the file the link leads to, so the link stays. within answers the
// directory a link's target may be written below, resolved, or "" where the
// caller could not write it directly, and denied are files and directories no
// link is written through to. A link that leads to nothing that can be written
// is replaced, and one to a directory that could be is ErrInvalid.
func Stage(root *os.Root, rel string, within func(target string) string, denied []fs.FileInfo) (*Staged, error) {
	temp := ".cella-write-" + rand.Text()
	s, err := through(filepath.Join(root.Name(), filepath.FromSlash(rel)), temp, within, denied)
	if !errors.Is(err, errOwnName) {
		return s, err
	}
	temp = path.Join(path.Dir(rel), temp)
	f, err := create(root, temp)
	if err != nil {
		return nil, err
	}
	return &Staged{File: f, dir: root, temp: temp, name: rel}, nil
}

// Commit puts the staged file in place. The caller has closed File.
func (s *Staged) Commit() error {
	if err := s.dir.Rename(s.temp, s.name); err != nil {
		return err
	}
	s.committed = true
	return nil
}

// Drop ends the write. It removes a staged file that was not committed.
func (s *Staged) Drop() {
	if !s.committed {
		_ = s.dir.Remove(s.temp)
	}
	if s.owned {
		_ = s.dir.Close()
	}
}

// create makes the file a body is staged in, which nothing may have made
// before it.
func create(dir *os.Root, name string) (*os.File, error) {
	return dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

// through stages a write that goes through the symbolic link at the host path
// link, and answers errOwnName, with the reason, where the write is to the
// name itself.
//
// A program of the sandbox can change every path while this runs. The
// directory of the link's target is therefore opened from the one within
// allows, a component at a time and through no link, and each is compared with
// denied once it is held open. The write then goes by that handle and a name
// in it, which nothing done to a path afterwards turns elsewhere.
func through(link, temp string, within func(target string) string, denied []fs.FileInfo) (*Staged, error) {
	target, err := resolve(link)
	if err != nil {
		return nil, ownName(err)
	}
	base := within(target)
	if base == "" {
		return nil, ownName(errors.New("the link leads to where no write may go"))
	}
	if target == base {
		return nil, errDirectory
	}
	dir, err := descend(base, strings.TrimPrefix(filepath.Dir(target), base), denied)
	if err != nil {
		return nil, ownName(err)
	}
	name := filepath.Base(target)
	info, err := dir.Lstat(name)
	if err == nil && refused(denied, info) {
		return nil, ownName(errors.Join(errDenied, dir.Close()))
	}
	if err == nil && info.IsDir() {
		return nil, errors.Join(errDirectory, dir.Close())
	}
	f, err := create(dir, temp)
	if err != nil {
		// A directory that takes no file is one no direct write reaches.
		return nil, ownName(errors.Join(err, dir.Close()))
	}
	return &Staged{File: f, dir: dir, owned: true, temp: temp, name: name}, nil
}

var (
	// errOwnName is a write that goes through no link.
	errOwnName   = errors.New("the write is to the name itself")
	errDenied    = errors.New("the link leads to a denied path")
	errDirectory = fmt.Errorf("%w: the link leads to a directory", driver.ErrInvalid)
)

func ownName(reason error) error { return fmt.Errorf("%w: %w", errOwnName, reason) }

// resolve is the path the symbolic link at link ends at, with every link on
// the way followed. The last name may be absent, since a write through a link
// makes the file it names; the directory it is in may not.
func resolve(link string) (string, error) {
	p := link
	for followed := range maxLinks {
		// The directory is not cleaned before it is followed: ".." after a
		// link is the parent of where the link leads.
		dir, name := filepath.Split(p)
		if name == "" || name == "." || name == ".." {
			return filepath.EvalSymlinks(p)
		}
		dir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", err
		}
		p = filepath.Join(dir, name)
		info, err := os.Lstat(p)
		switch {
		case followed > 0 && errors.Is(err, fs.ErrNotExist):
			return p, nil
		case err != nil:
			return "", err
		case info.Mode()&fs.ModeSymlink != 0:
			// The next link of the chain.
		case followed == 0:
			return "", errors.New("the name is no link")
		default:
			return p, nil
		}
		to, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(to) {
			to = dir + string(filepath.Separator) + to
		}
		p = to
	}
	return "", errors.New("too many links")
}

// descend opens the directory rel below base through no link, and refuses one
// that is, or is below, any of denied.
func descend(base, rel string, denied []fs.FileInfo) (*os.Root, error) {
	dir, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if name == "" {
			continue
		}
		next, err := child(dir, name, denied)
		if err = errors.Join(err, dir.Close()); err != nil {
			if next != nil {
				err = errors.Join(err, next.Close())
			}
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

// child opens the directory name of dir. A name that is a link, or that was
// made one between the two looks at it, is not that directory.
func child(dir *os.Root, name string, denied []fs.FileInfo) (*os.Root, error) {
	named, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	next, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := next.Stat(".")
	if err == nil && (!os.SameFile(named, opened) || refused(denied, opened)) {
		err = fmt.Errorf("%s is not a directory the write may reach", name)
	}
	if err != nil {
		return nil, errors.Join(err, next.Close())
	}
	return next, nil
}

// refused reports whether info describes one of denied.
func refused(denied []fs.FileInfo, info fs.FileInfo) bool {
	return slices.ContainsFunc(denied, func(d fs.FileInfo) bool { return os.SameFile(d, info) })
}
