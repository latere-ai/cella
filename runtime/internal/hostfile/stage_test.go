// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package hostfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	driver "latere.ai/x/cella/runtime"
)

// tree is a workspace beside a directory no write may reach.
type tree struct {
	t             *testing.T
	base, outside string
	root          *os.Root
}

func newTree(t *testing.T) tree {
	t.Helper()
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := tree{t: t, base: filepath.Join(top, "work"), outside: filepath.Join(top, "outside")}
	for _, dir := range []string{"conf/deep", "secret", "../outside"} {
		if err := os.MkdirAll(filepath.Join(w.base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"conf/app", "secret/key", "../outside/file"} {
		w.put(name)
	}
	if w.root, err = os.OpenRoot(w.base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.root.Close() })
	return w
}

func (w tree) put(name string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.base, name), []byte("old"), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w tree) link(target, name string) {
	w.t.Helper()
	if err := os.Symlink(target, filepath.Join(w.base, name)); err != nil {
		w.t.Fatal(err)
	}
}

func (w tree) within(target string) string {
	if strings.HasPrefix(target, w.base+"/") || target == w.base {
		return w.base
	}
	return ""
}

func (w tree) read(name string) string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.base, name))
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}

// write is one whole write of "new" to name.
func (w tree) write(name string, within func(string) string, denied ...fs.FileInfo) error {
	s, err := Stage(w.root, name, within, denied)
	if err != nil {
		return err
	}
	defer s.Drop()
	_, err = s.File.WriteString("new")
	if err = errors.Join(err, s.File.Close()); err != nil {
		return err
	}
	return s.Commit()
}

// left fails the test over a staged file a write did not take away.
func (w tree) left() {
	w.t.Helper()
	for _, dir := range []string{w.base, w.outside} {
		if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
			if strings.Contains(p, ".cella-write-") {
				w.t.Errorf("a write left %s", p)
			}
			return err
		}); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w tree) isLink(name string) bool {
	w.t.Helper()
	info, err := os.Lstat(filepath.Join(w.base, name))
	if err != nil {
		w.t.Fatal(err)
	}
	return info.Mode()&fs.ModeSymlink != 0
}

// TestStageGoesThroughALink: the write lands in the file the link leads to
// and the link stays, whichever way the link is written.
func TestStageGoesThroughALink(t *testing.T) {
	for name, tc := range map[string]struct{ to, lands string }{
		"Relative":             {"conf/app", "conf/app"},
		"Absolute":             {"BASE/conf/app", "conf/app"},
		"ThroughAnother":       {"again", "conf/app"},
		"ThroughADirectory":    {"folder/app", "conf/app"},
		"AboveWhereALinkLeads": {"deep/../app", "conf/app"},
		"NotThereYet":          {"conf/made", "conf/made"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTree(t)
			w.link("conf/app", "again")
			w.link("conf", "folder")
			w.link("conf/deep", "deep")
			w.link(strings.Replace(tc.to, "BASE", w.base, 1), "link")
			if err := w.write("link", w.within); err != nil {
				t.Fatal(err)
			}
			if got := w.read(tc.lands); got != "new" || !w.isLink("link") {
				t.Errorf("%s holds %q, and the link stayed: %t", tc.lands, got, w.isLink("link"))
			}
			w.left()
		})
	}
}

// TestStageReplacesALinkThatLeadsNowhereItMayWrite: the name takes the file
// and what the link led to is as it was.
func TestStageReplacesALinkThatLeadsNowhereItMayWrite(t *testing.T) {
	for name, to := range map[string]string{
		"Outside":            "../outside/file",
		"OutsideNotThereYet": "../outside/made",
		"NoDirectory":        "absent/file",
		"NoDirectoryAtAll":   "absent/",
		"InACircle":          "link",
		"BelowAFile":         "conf/app/file",
		"Denied":             "secret/key",
		"DeniedNotThereYet":  "secret/made",
		"DeniedBySecondName": "conf/alias",
	} {
		t.Run(name, func(t *testing.T) {
			w := newTree(t)
			if err := os.Link(filepath.Join(w.base, "secret/key"), filepath.Join(w.base, "conf/alias")); err != nil {
				t.Fatal(err)
			}
			w.link(to, "link")
			var denied []fs.FileInfo
			for _, p := range []string{"secret", "secret/key"} {
				info, err := os.Lstat(filepath.Join(w.base, p))
				if err != nil {
					t.Fatal(err)
				}
				denied = append(denied, info)
			}
			if err := w.write("link", w.within, denied...); err != nil {
				t.Fatal(err)
			}
			if w.isLink("link") || w.read("link") != "new" {
				t.Errorf("the name is a link: %t", w.isLink("link"))
			}
			for _, p := range []string{"../outside/file", "secret/key", "conf/alias", "conf/app"} {
				if got := w.read(p); got != "old" {
					t.Errorf("%s holds %q", p, got)
				}
			}
			for _, p := range []string{"../outside/made", "secret/made"} {
				if _, err := os.Lstat(filepath.Join(w.base, p)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s was made: %v", p, err)
				}
			}
			w.left()
		})
	}
}

// TestStageRefusesALinkToADirectory: a file does not take a directory's
// place through a link, the workspace itself included.
func TestStageRefusesALinkToADirectory(t *testing.T) {
	for name, to := range map[string]string{"Below": "conf", "Slash": "conf/", "Itself": ".", "Above": "conf/.."} {
		t.Run(name, func(t *testing.T) {
			w := newTree(t)
			w.link(to, "link")
			if err := w.write("link", w.within); !errors.Is(err, driver.ErrInvalid) {
				t.Errorf("a write to a link to %q answered %v", to, err)
			}
			if !w.isLink("link") {
				t.Error("the refused write took the link")
			}
			w.left()
		})
	}
}

// TestStageHoldsWhatItChecked: a program that changes the paths after they
// were allowed turns no write elsewhere. Before the directory is held the
// write goes to the name, and after it goes to the directory that was held.
func TestStageHoldsWhatItChecked(t *testing.T) {
	swap := func(w tree, to string) {
		w.t.Helper()
		if err := os.Rename(filepath.Join(w.base, "conf"), filepath.Join(w.base, "moved")); err != nil {
			w.t.Fatal(err)
		}
		w.link(to, "conf")
	}
	secret := func(w tree) fs.FileInfo {
		w.t.Helper()
		info, err := os.Lstat(filepath.Join(w.base, "secret"))
		if err != nil {
			w.t.Fatal(err)
		}
		return info
	}
	for _, to := range []string{"secret", "../outside"} {
		t.Run("BeforeItIsHeld/"+filepath.Base(to), func(t *testing.T) {
			w := newTree(t)
			w.link("conf/file", "link")
			err := w.write("link", func(target string) string {
				base := w.within(target)
				swap(w, to)
				return base
			}, secret(w))
			if err != nil {
				t.Fatal(err)
			}
			if w.read("link") != "new" || w.isLink("link") {
				t.Error("the write did not go to the name")
			}
			if got := w.read("../outside/file"); got != "old" {
				t.Errorf("the file outside holds %q", got)
			}
			if _, err := os.Lstat(filepath.Join(w.base, "secret/file")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the write reached the denied directory: %v", err)
			}
			w.left()
		})
		t.Run("OnceItIsHeld/"+filepath.Base(to), func(t *testing.T) {
			w := newTree(t)
			w.link("conf/app", "link")
			s, err := Stage(w.root, "link", w.within, []fs.FileInfo{secret(w)})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Drop()
			swap(w, to)
			if _, err = s.File.WriteString("new"); err != nil {
				t.Fatal(err)
			}
			if err = errors.Join(s.File.Close(), s.Commit()); err != nil {
				t.Fatal(err)
			}
			if got := w.read("moved/app"); got != "new" {
				t.Errorf("the directory that was held has %q", got)
			}
			if got := w.read("../outside/file"); got != "old" {
				t.Errorf("the file outside holds %q", got)
			}
			if _, err := os.Lstat(filepath.Join(w.base, "secret/app")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the write reached the denied directory: %v", err)
			}
		})
	}
}

// TestStageDropsWhatIsNotCommitted: a write that ends early leaves the name,
// the link and its target as they were, and a name that takes no file is the
// filesystem's own error.
func TestStageDropsWhatIsNotCommitted(t *testing.T) {
	w := newTree(t)
	w.link("conf/app", "link")
	for _, name := range []string{"link", "conf/app"} {
		s, err := Stage(w.root, name, w.within, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.File.Close(); err != nil {
			t.Fatal(err)
		}
		s.Drop()
	}
	if w.read("conf/app") != "old" || !w.isLink("link") {
		t.Error("a write that was dropped changed what it named")
	}
	w.left()
	if _, err := Stage(w.root, "absent/file", w.within, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a write below no directory answered %v", err)
	}
	s, err := Stage(w.root, "conf/deep", w.within, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Drop()
	if err = errors.Join(s.File.Close(), s.Commit()); err == nil {
		t.Error("a file took the place of a directory")
	}
}

// TestStageReplacesALinkIntoADirectoryThatTakesNoFile: no direct write
// reaches the target either.
func TestStageReplacesALinkIntoADirectoryThatTakesNoFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into every directory")
	}
	w := newTree(t)
	w.link("conf/app", "link")
	conf := filepath.Join(w.base, "conf")
	if err := os.Chmod(conf, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(conf, 0o755) })
	if err := w.write("link", w.within); err != nil {
		t.Fatal(err)
	}
	if w.isLink("link") || w.read("conf/app") != "old" {
		t.Error("the write did not go to the name")
	}
}
