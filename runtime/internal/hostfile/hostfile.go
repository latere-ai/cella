// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

// Package hostfile is what the drivers whose files are the host's own share:
// the parents a write needs, an entry as the contract describes one, and a
// copy that ends with its context. Each driver turns the filesystem's errors
// into the contract's in its own words.
package hostfile

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	driver "latere.ai/x/cella/runtime"
)

// Parents creates the directories above rel. A parent that exists and is not
// a directory is the caller's mistake, not the filesystem's failure, and the
// portable error for it says only that the operation could not be done.
func Parents(root *os.Root, rel string) error {
	dir := path.Dir(rel)
	if dir == "." {
		return nil
	}
	err := root.MkdirAll(dir, 0o700)
	if err == nil {
		return nil
	}
	if name, yes := NotADirectory(root, dir); yes {
		return fmt.Errorf("%w: %s is not a directory", driver.ErrInvalid, name)
	}
	return err
}

// NotADirectory names the first component at or above rel that exists, and
// says whether it is something other than a directory. The portable error for
// a path below a file says only that the operation could not be done, so the
// reason is read back here.
func NotADirectory(root *os.Root, rel string) (string, bool) {
	for above := rel; above != "." && above != "/"; above = path.Dir(above) {
		if info, err := root.Lstat(above); err == nil {
			return above, !info.IsDir()
		}
	}
	return "", false
}

// Describe renders one entry as the contract's FileInfo.
func Describe(p string, info fs.FileInfo) driver.FileInfo {
	size := info.Size()
	if info.IsDir() {
		size = 0
	}
	return driver.FileInfo{
		Name:    path.Base(p),
		Path:    p,
		Size:    size,
		Mode:    info.Mode() & (fs.ModePerm | fs.ModeDir),
		ModTime: info.ModTime().UTC(),
		IsDir:   info.IsDir(),
	}
}

// Reader reads r until its context ends, which ends a copy with it.
func Reader(ctx context.Context, r io.Reader) io.Reader {
	return &contextReader{ctx: ctx, r: r}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
