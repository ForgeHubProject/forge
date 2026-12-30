package fhr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeT writes a file in a directory of the test's own and returns its path.
func writeT(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Files forge already has on disk go to the handler by path as they are:
// nothing is copied into a call directory.
func TestDiffFilesHandsTheFilesAsTheyAre(t *testing.T) {
	h, log, cache := fakeBinary(t, "1.1")
	base, head := writeT(t, "base.fake", "old model"), writeT(t, "head.fake", "new model")
	d, err := h.DiffFiles(base, head)
	if err != nil {
		t.Fatal(err)
	}
	if c := d.Changes; len(c) != 1 || c[0].Before != "old model" || c[0].After != "new model" {
		t.Fatalf("diff = %+v", d)
	}
	subs, reqs := requests(t, log)
	if strings.Join(subs, " ") != "info call" {
		t.Fatalf("subcommands = %v", subs)
	}
	if f := reqs[1].Files; len(f) != 2 || f[0] != base || f[1] != head {
		t.Fatalf("files = %q, want %q and %q", f, base, head)
	}
	if _, err := os.Stat(filepath.Join(cache, "forge", "tmp")); !os.IsNotExist(err) {
		t.Errorf("handing files on made forge's scratch directory: %v", err)
	}
}

// A side with no file is the empty path, as the protocol gives it.
func TestDiffFilesHandsAnAbsentSideAsTheEmptyPath(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.1")
	d, err := h.DiffFiles("", writeT(t, "head.fake", "added"))
	if err != nil || d.Changes[0].Before != "" || d.Changes[0].After != "added" {
		t.Fatalf("diff = %+v, %v", d, err)
	}
	if _, reqs := requests(t, log); reqs[1].Files[0] != "" {
		t.Fatalf("files = %q", reqs[1].Files)
	}
}

// A handler that can't take files is handed their bytes, so DiffFiles is safe
// to call on any handler.
func TestDiffFilesReadsTheFilesForAProtocol10Handler(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.0")
	if h.TakesFiles() {
		t.Fatal("a protocol 1.0 handler says it takes files")
	}
	d, err := h.DiffFiles(writeT(t, "base.fake", "old"), "")
	if err != nil || d.Changes[0].Before != "old" || d.Changes[0].After != "" {
		t.Fatalf("diff = %+v, %v", d, err)
	}
	if subs, _ := requests(t, log); strings.Join(subs, " ") != "info diff" {
		t.Fatalf("subcommands = %v, want the 1.0 diff", subs)
	}
}

// A preview of a file is written to the file forge names.
func TestPreviewFileWritesThePreviewWhereItIsTold(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.1")
	p, ok := h.Previewer()
	if !ok {
		t.Fatal("no previewer")
	}
	in, out := writeT(t, "model.fake", "obj"), filepath.Join(t.TempDir(), "preview.glb")
	if err := p.(interface{ PreviewFile(in, out string) error }).PreviewFile(in, out); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "OBJ" {
		t.Fatalf("preview = %q, %v", b, err)
	}
	_, reqs := requests(t, log)
	if r := reqs[1]; r.Op != "preview" || len(r.Files) != 1 || r.Files[0] != in || r.Out != out {
		t.Fatalf("request = %+v", r)
	}
}

// Any of forge's scratch directories a killed forge left a day ago goes, a
// younger one stays, and so does anything forge didn't make.
func TestWorkDirSweepsEveryKindForgeMakes(t *testing.T) {
	_, _, cache := fakeBinary(t, "1.1")
	root := filepath.Join(cache, "forge", "tmp")
	old := time.Now().Add(-2 * callStaleAfter)
	dirs := map[string]bool{"call-old": true, "files-old": true, "files-new": false, "keep-old": true}
	for name, stale := range dirs {
		d := filepath.Join(root, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if stale {
			if err := os.Chtimes(d, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	made, err := WorkDir("files-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(made), "files-") || filepath.Dir(made) != root {
		t.Errorf("made %s, want a files- directory in %s", made, root)
	}
	for name, gone := range map[string]bool{"call-old": true, "files-old": true, "files-new": false, "keep-old": false} {
		_, err := os.Stat(filepath.Join(root, name))
		if gone != os.IsNotExist(err) {
			t.Errorf("%s: gone = %v, want %v", name, os.IsNotExist(err), gone)
		}
	}
}
