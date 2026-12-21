// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package hostfile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	driver "latere.ai/x/cella/runtime"
)

// TestParents: the directories above a file are made, a file where one of
// them would go is the caller's mistake and is named, and any other failure
// is the filesystem's own.
func TestParents(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err = os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"top", "a/b/c"} {
		if err = Parents(root, rel); err != nil {
			t.Errorf("Parents(%q) = %v", rel, err)
		}
	}
	info, err := os.Stat(filepath.Join(dir, "a", "b"))
	if err != nil || !info.IsDir() {
		t.Fatalf("the parents of a/b/c were not made: %v", err)
	}
	if got := Describe("a/b", info); got.Name != "b" || got.Path != "a/b" || got.Size != 0 || !got.IsDir || got.Mode&fs.ModeDir == 0 {
		t.Errorf("Describe = %+v", got)
	}
	if err = Parents(root, "file/under/it"); !errors.Is(err, driver.ErrInvalid) || !strings.Contains(err.Error(), "file is not a directory") {
		t.Errorf("a file in a parent's place answered %v", err)
	}
	if name, yes := NotADirectory(root, "absent/below"); yes {
		t.Errorf("a path with nothing above it names %q", name)
	}
	_ = root.Close()
	if err = Parents(root, "x/y"); err == nil || errors.Is(err, driver.ErrInvalid) {
		t.Errorf("a closed root answered %v, want the filesystem's own error", err)
	}
}

// TestReaderEndsWithItsContext: a read after the context ended answers the
// context's error, and one before it reads.
func TestReaderEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := Reader(ctx, strings.NewReader("body"))
	if n, err := r.Read(make([]byte, 2)); n != 2 || err != nil {
		t.Fatalf("Read = %d, %v", n, err)
	}
	cancel()
	if _, err := r.Read(make([]byte, 2)); !errors.Is(err, context.Canceled) {
		t.Fatalf("a read past the context answered %v", err)
	}
}
