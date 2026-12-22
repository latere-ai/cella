// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package local

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	driver "latere.ai/x/cella/runtime"
)

// credential puts a file below dir, the folder a test denies, and returns
// its path.
func credential(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "token.txt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("withheld"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// exported is the names an export of path holds.
func exported(t *testing.T, d *Driver, id, path string) []string {
	t.Helper()
	var archive bytes.Buffer
	if err := d.ExportTar(t.Context(), id, []string{path}, &archive); err != nil {
		t.Fatalf("exporting %s: %v", path, err)
	}
	var names []string
	for tr := tar.NewReader(&archive); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
}

// TestTheDenyTableHoldsInEverySpelling: on a volume that answers to a name
// in any case, a denied folder is denied under each of them, to every file
// operation, as a workspace, as a grant and as a read path, and the home
// directory and a system directory are no grant either.
func TestTheDenyTableHoldsInEverySpelling(t *testing.T) {
	shim(t)
	h := newHost(t)
	conf := filepath.Join(h.home, "conf")
	credential(t, filepath.Join(conf, "vault"))
	if _, err := os.Stat(filepath.Join(conf, "VAULT")); err != nil {
		t.Skip("this volume reads a name's case")
	}
	options := Options{Deny: []string{"~/conf/vault", "~/conf/later"}, Grants: []Grant{{Path: conf, Write: true}}, Lookup: os.LookupEnv}
	d := h.open(t, options)
	const id = "sbx_spelling"
	sandbox(t, d, driver.CreateSpec{ID: id, Workspace: driver.Workspace{Path: conf, Host: conf}})
	ctx := t.Context()
	for _, folder := range []string{"vault", "Vault", "VAULT"} {
		inside := filepath.Join(conf, folder, "token.txt")
		_, _, open := d.Open(ctx, id, inside)
		_, stat := d.Stat(ctx, id, inside)
		_, list := d.ReadDir(ctx, id, filepath.Join(conf, folder))
		_, write := d.Write(ctx, id, driver.WriteRequest{Path: filepath.Join(conf, folder, "new"), Body: strings.NewReader("x")})
		for operation, err := range map[string]error{
			"open": open, "stat": stat, "list": list, "write": write,
			"mkdir":  d.Mkdir(ctx, id, filepath.Join(conf, folder, "sub")),
			"remove": d.Remove(ctx, id, inside),
			"move":   d.Move(ctx, id, inside, filepath.Join(conf, "taken")),
			"export": d.ExportTar(ctx, id, []string{filepath.Join(conf, folder)}, io.Discard),
		} {
			if !errors.Is(err, driver.ErrInvalid) {
				t.Errorf("%s in %s answered %v", operation, folder, err)
			}
		}
		workspace := filepath.Join(conf, folder)
		if _, err := d.Create(ctx, driver.CreateSpec{ID: "sbx_workspace", Workspace: driver.Workspace{Path: workspace, Host: workspace}}); !errors.Is(err, driver.ErrWorkspaceNotGranted) {
			t.Errorf("a sandbox in %s answered %v", folder, err)
		}
	}
	// An entry that is not there yet is held by its name.
	if err := d.Mkdir(ctx, id, filepath.Join(conf, "LATER")); !errors.Is(err, driver.ErrInvalid) {
		t.Errorf("making a denied folder that does not exist answered %v", err)
	}
	for _, path := range []string{filepath.Join(h.home, ".SSH"), strings.ToUpper(h.home), "/USR/local"} {
		if _, err := New(Options{DataDir: tempDir(t), Home: h.home, Grants: []Grant{{Path: path}}}); !errors.Is(err, driver.ErrInvalid) {
			t.Errorf("the grant %s answered %v", path, err)
		}
	}
	for _, path := range []string{filepath.Join(h.home, ".SSH", "config"), strings.ToUpper(h.home), "/USR"} {
		if _, err := New(Options{DataDir: tempDir(t), Home: h.home, ReadPaths: []string{path}}); !errors.Is(err, driver.ErrInvalid) {
			t.Errorf("the read path %s answered %v", path, err)
		}
	}
}

// TestTheDenyTableHoldsByWhatAPathIs: a second name of a denied file, which
// a hard link is, is denied to a read and left out of a listing and an
// export, on every host.
func TestTheDenyTableHoldsByWhatAPathIs(t *testing.T) {
	shim(t)
	h := newHost(t)
	alias := filepath.Join(h.project, "alias.txt")
	if err := os.Link(filepath.Join(h.project, "secret.txt"), alias); err != nil {
		t.Fatal(err)
	}
	d := h.open(t, Options{Deny: []string{"~/project/secret.txt"}, Lookup: os.LookupEnv})
	const id = "sbx_alias"
	sandbox(t, d, driver.CreateSpec{ID: id, Workspace: driver.Workspace{Path: h.project, Host: h.project}})
	if _, _, err := d.Open(t.Context(), id, alias); !errors.Is(err, driver.ErrInvalid) {
		t.Errorf("a second name of a denied file opened: %v", err)
	}
	entries, err := d.ReadDir(t.Context(), id, h.project)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "notes.txt" {
		t.Errorf("the listing holds %+v, want notes.txt alone", entries)
	}
	if names := exported(t, d, id, h.project); !slices.Equal(names, []string{".", "notes.txt"}) {
		t.Errorf("the export holds %v, want the folder and notes.txt", names)
	}
}

// TestAFolderAboveADeniedPathStays: a folder that holds a denied path is
// neither moved nor removed, through a link to its parent either, and a
// folder does not move to where the deny table would name something in it.
// The folders beside it move and go as before.
func TestAFolderAboveADeniedPathStays(t *testing.T) {
	shim(t)
	h := newHost(t)
	conf := filepath.Join(h.home, "conf")
	secret := credential(t, filepath.Join(conf, "tools", "vault"))
	credential(t, filepath.Join(conf, "other", "vault"))
	credential(t, filepath.Join(conf, "plain"))
	if err := os.Symlink(".", filepath.Join(conf, "here")); err != nil {
		t.Fatal(err)
	}
	d := h.open(t, Options{Deny: []string{"~/conf/tools/vault", "~/conf/later/vault"}, Grants: []Grant{{Path: conf, Write: true}}, Lookup: os.LookupEnv})
	const id = "sbx_above"
	sandbox(t, d, driver.CreateSpec{ID: id, Workspace: driver.Workspace{Path: conf, Host: conf}})
	ctx := t.Context()
	for _, folder := range []string{"tools", "here/tools"} {
		if err := d.Move(ctx, id, filepath.Join(conf, folder), filepath.Join(conf, "moved")); !errors.Is(err, driver.ErrInvalid) {
			t.Errorf("moving %s answered %v", folder, err)
		}
		if err := d.Remove(ctx, id, filepath.Join(conf, folder)); !errors.Is(err, driver.ErrInvalid) {
			t.Errorf("removing %s answered %v", folder, err)
		}
	}
	if err := d.Move(ctx, id, filepath.Join(conf, "other"), filepath.Join(conf, "later")); !errors.Is(err, driver.ErrInvalid) {
		t.Errorf("moving a folder onto a denied path's parent answered %v", err)
	}
	if body, err := os.ReadFile(secret); err != nil || string(body) != "withheld" {
		t.Errorf("the denied file reads %q, %v", body, err)
	}
	if err := d.Move(ctx, id, filepath.Join(conf, "other"), filepath.Join(conf, "elsewhere")); err != nil {
		t.Errorf("moving a folder that holds nothing denied: %v", err)
	}
	if err := d.Remove(ctx, id, filepath.Join(conf, "plain")); err != nil {
		t.Errorf("removing a folder that holds nothing denied: %v", err)
	}
}

// TestAWriteGoesThroughALinkOnlyWhereAWriteMay: a link in the workspace takes
// a write to the file it leads to where that file could be written by its own
// path, the sandbox's scratch directories included. A link to a denied path,
// to a folder the host grants read-only and to one it does not grant is
// replaced, and the file it led to stays as it was.
func TestAWriteGoesThroughALinkOnlyWhereAWriteMay(t *testing.T) {
	shim(t)
	h := newHost(t)
	d := h.open(t, Options{Deny: []string{"~/project/secret.txt", "~/project/vault", "~/project/later"}, Lookup: os.LookupEnv})
	const id = "sbx_through"
	sandbox(t, d, driver.CreateSpec{ID: id, Workspace: driver.Workspace{Path: h.project, Host: h.project}})
	state, err := d.Inspect(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"vault", "open"} {
		if err := os.Mkdir(filepath.Join(h.project, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	scratch := filepath.Join(state.Paths.Tmp, "file")
	outside := filepath.Join(h.home, "elsewhere.txt")
	for _, p := range []string{filepath.Join(h.project, "vault", "key"), filepath.Join(h.project, "open", "file"), scratch, outside} {
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		target  string
		through bool
	}{
		"in the workspace":        {filepath.Join(h.project, "open", "file"), true},
		"in the scratch":          {scratch, true},
		"denied":                  {filepath.Join(h.project, "secret.txt"), false},
		"in a denied folder":      {filepath.Join(h.project, "vault", "key"), false},
		"denied, not there yet":   {filepath.Join(h.project, "later"), false},
		"in a read-only grant":    {filepath.Join(h.docs, "readme.txt"), false},
		"in a folder not granted": {outside, false},
	} {
		t.Run(name, func(t *testing.T) {
			before, err := os.ReadFile(tc.target)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			link := filepath.Join(h.project, "link")
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Remove(link) }()
			if _, err := d.Write(t.Context(), id, driver.WriteRequest{Path: link, Body: strings.NewReader("written")}); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(link)
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(tc.target)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if linked := info.Mode()&os.ModeSymlink != 0; linked != tc.through {
				t.Errorf("the link stayed: %t, want %t", linked, tc.through)
			}
			if want := map[bool]string{true: "written", false: string(before)}[tc.through]; string(after) != want {
				t.Errorf("the target holds %q, want %q", after, want)
			}
		})
	}
}
