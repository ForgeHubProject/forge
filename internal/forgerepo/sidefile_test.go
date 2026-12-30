package forgerepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/fhr"
	"github.com/forgehubproject/forge/internal/handler"
	"github.com/forgehubproject/forge/internal/lfstest"
)

// fileEcho is a handler that takes files (FHR protocol 1.1): it records the
// paths it was handed and what they held, and fails a test that hands it bytes.
type fileEcho struct {
	t     *testing.T
	files *[2]string // the paths of the last DiffFiles call
	held  *[2]string // what they held
}

func (fileEcho) Match(path string) bool { return strings.HasSuffix(path, ".echo") }
func (fileEcho) Format() string         { return "echo-files" }
func (fileEcho) TakesFiles() bool       { return true }

func (h fileEcho) Diff(_, _ handler.Blob) (handler.StructuredDiff, error) {
	h.t.Error("a handler that takes files was handed bytes")
	return handler.StructuredDiff{}, nil
}

func (h fileEcho) DiffFiles(base, head string) (handler.StructuredDiff, error) {
	*h.files = [2]string{base, head}
	for i, p := range []string{base, head} {
		h.held[i] = ""
		if p != "" {
			b, err := os.ReadFile(p)
			if err != nil {
				return handler.StructuredDiff{}, err
			}
			h.held[i] = string(b)
		}
	}
	return handler.StructuredDiff{Version: "1.0", Format: "echo-files"}, nil
}

func (fileEcho) Merge(_, _, _ handler.Blob) (handler.Blob, *handler.ConflictInfo, error) {
	return nil, nil, errors.New("not used")
}

// fileEchoCompare compares model.echo with a fileEcho handler, and returns what
// it was handed as well as the comparison, closed when the test ends.
func fileEchoCompare(t *testing.T, repo string, base, head Source) (FileComparison, [2]string, [2]string, error) {
	t.Helper()
	var files, held [2]string
	reg := handler.NewRegistry()
	reg.Register(fileEcho{t: t, files: &files, held: &held})
	fc, err := CompareFile(context.Background(), repo, reg, "model.echo", base, head)
	t.Cleanup(func() { _ = fc.Close() })
	return fc, files, held, err
}

// ownCache points forge's scratch directory at one of the test's own.
func ownCache(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("HOME", dir)
	return fhr.CallTempRoot()
}

// scratchDirs lists the comparison scratch directories forge has left.
func scratchDirs(t *testing.T, root string) []string {
	t.Helper()
	dirs, _ := filepath.Glob(filepath.Join(root, "files-*"))
	return dirs
}

// gitRepo makes a repository with one commit per map of path to content.
func gitRepo(t *testing.T, commits ...map[string]string) string {
	t.Helper()
	lfstest.Setup(t)
	repo := t.TempDir()
	lfstest.Git(t, repo, "init", "--quiet")
	for _, files := range commits {
		for p, content := range files {
			lfstest.Write(t, filepath.Join(repo, p), content)
		}
		lfstest.Git(t, repo, "add", "--all")
		lfstest.Git(t, repo, "commit", "--quiet", "-m", "commit")
	}
	return repo
}

// A handler that takes files is handed the working tree's own file, and a
// revision's blob streamed to a file of forge's own, which Close removes.
func TestCompareFileHandsAFileTakingHandlerFilesNotBytes(t *testing.T) {
	root := ownCache(t)
	big := strings.Repeat("a large blob, past the size of any pointer\n", 100)
	repo := gitRepo(t, map[string]string{"model.echo": "small\n"}, map[string]string{"model.echo": big})
	lfstest.Write(t, filepath.Join(repo, "model.echo"), "work in progress\n")

	fc, files, held, err := fileEchoCompare(t, repo, revision(t, repo, "HEAD"), WorktreeSource())
	if err != nil {
		t.Fatal(err)
	}
	if fc.Base != nil || fc.Head != nil {
		t.Fatal("the comparison held the bytes")
	}
	if held != [2]string{big, "work in progress\n"} {
		t.Fatalf("the handler read %q", held)
	}
	if want := filepath.Join(repo, "model.echo"); files[1] != want || fc.HeadFile != want {
		t.Errorf("the working tree side is %q, want the file itself, %s", files[1], want)
	}
	if !strings.HasPrefix(files[0], root) || fc.BaseFile != files[0] {
		t.Errorf("HEAD's blob went to %q, not under forge's cache %s", files[0], root)
	}

	// A blob small enough to be a pointer, and isn't one, is written out too.
	_, files, held, err = fileEchoCompare(t, repo, revision(t, repo, "HEAD~1"), revision(t, repo, "HEAD"))
	if err != nil || held != [2]string{"small\n", big} {
		t.Fatalf("HEAD~1 against HEAD: %v, read %q", err, held)
	}

	if err := fc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fc.BaseFile); !os.IsNotExist(err) {
		t.Errorf("Close left the streamed blob: %v", err)
	}
	if _, err := os.Stat(fc.HeadFile); err != nil {
		t.Errorf("Close removed the working tree's own file: %v", err)
	}
}

// A side that holds no such file is the empty path, which the handler reads as
// an empty blob.
func TestCompareFileHandsAnAbsentSideAsTheEmptyPath(t *testing.T) {
	ownCache(t)
	repo := gitRepo(t, map[string]string{"other.txt": "x\n"}, map[string]string{"model.echo": "added\n"})
	fc, files, _, err := fileEchoCompare(t, repo, revision(t, repo, "HEAD~1"), revision(t, repo, "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if files[0] != "" || fc.BaseFound || !fc.HeadFound {
		t.Fatalf("handed %q, found %v/%v", files, fc.BaseFound, fc.HeadFound)
	}
}

// A symlink's side is the path it names, as a revision holds it, not the file
// it points to.
func TestCompareFileHandsASymlinkAsItsTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	ownCache(t)
	repo := gitRepo(t, map[string]string{"real.echo": "the real file\n"})
	if err := os.Symlink("real.echo", filepath.Join(repo, "model.echo")); err != nil {
		t.Fatal(err)
	}
	_, _, held, err := fileEchoCompare(t, repo, revision(t, repo, "HEAD"), WorktreeSource())
	if err != nil || held[1] != "real.echo" {
		t.Fatalf("%v, read %q", err, held)
	}
}

// A file kept in Git LFS is handed as the object git-lfs keeps in the local
// store, nothing copied; one not downloaded yet is smudged into a scratch file,
// and git-lfs keeps it in the store for the next comparison.
func TestCompareFileHandsGitLFSFilesFromTheLocalStore(t *testing.T) {
	root := ownCache(t)
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.echo",
		map[string]string{"model.echo": "first version\n"},
		map[string]string{"model.echo": "second version\n"})
	clone := lfstest.Clone(t, remote)
	store := func(content string) string {
		oid := lfstest.OID(content)
		return filepath.Join(clone, ".git", "lfs", "objects", oid[:2], oid[2:4], oid)
	}

	_, files, held, err := fileEchoCompare(t, clone, revision(t, clone, "HEAD"), WorktreeSource())
	if err != nil || held != [2]string{"second version\n", "second version\n"} {
		t.Fatalf("%v, read %q", err, held)
	}
	if files[0] != store("second version\n") {
		t.Errorf("HEAD's LFS file came from %q, want the store's %s", files[0], store("second version\n"))
	}

	_, files, held, err = fileEchoCompare(t, clone, revision(t, clone, "HEAD~1"), revision(t, clone, "HEAD"))
	if err != nil || held != [2]string{"first version\n", "second version\n"} {
		t.Fatalf("%v, read %q", err, held)
	}
	if !strings.HasPrefix(files[0], root) {
		t.Errorf("the version not downloaded yet came from %q, want a scratch file", files[0])
	}
	if !lfstest.Stored(t, clone, "first version\n") {
		t.Fatal("git-lfs should keep what it downloaded")
	}
	_, files, _, err = fileEchoCompare(t, clone, revision(t, clone, "HEAD~1"), revision(t, clone, "HEAD"))
	if err != nil || files[0] != store("first version\n") {
		t.Errorf("the second comparison read %q (%v), want the store's copy", files[0], err)
	}
}

// git-lfs's store is wherever lfs.storage puts it, and a pointer git-lfs left
// in the working tree is handed as the file it stands for.
func TestCompareFileFindsTheStoreLFSStorageNames(t *testing.T) {
	ownCache(t)
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.echo", map[string]string{"model.echo": "the file\n"})
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
	clone := lfstest.Clone(t, remote)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	lfstest.Git(t, clone, "config", "lfs.storage", "elsewhere")
	lfstest.Git(t, clone, "lfs", "fetch")
	oid := lfstest.OID("the file\n")
	want := filepath.Join(clone, ".git", "elsewhere", "objects", oid[:2], oid[2:4], oid)
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("git lfs fetch didn't store it under lfs.storage: %v", err)
	}

	_, files, held, err := fileEchoCompare(t, clone, revision(t, clone, "HEAD"), WorktreeSource())
	if err != nil || held != [2]string{"the file\n", "the file\n"} {
		t.Fatalf("%v, read %q", err, held)
	}
	if files[0] != want || files[1] != want {
		t.Errorf("handed %q, want the object under lfs.storage on both sides", files)
	}
}

// When git-lfs can't get a file, the comparison says why, as it does for bytes;
// the handler is handed nothing, and no scratch file is left.
func TestCompareFileSaysWhyAGitLFSFileIsMissingAndLeavesNothing(t *testing.T) {
	root := ownCache(t)
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.echo",
		map[string]string{"model.echo": "an earlier version\n"},
		map[string]string{"model.echo": "the latest version\n"})
	clone := lfstest.Clone(t, remote)
	lfstest.DropRemoteObjects(t, remote)

	_, files, _, err := fileEchoCompare(t, clone, revision(t, clone, "HEAD"), revision(t, clone, "HEAD~1"))
	var unavailable *LFSUnavailableError
	if !errors.As(err, &unavailable) || !strings.Contains(err.Error(), "model.echo at HEAD~1") {
		t.Fatalf("want an LFSUnavailableError for HEAD~1, got %v", err)
	}
	if files != [2]string{} {
		t.Fatalf("the handler was handed %q", files)
	}
	for _, d := range scratchDirs(t, root) {
		if left, _ := os.ReadDir(d); len(left) > 0 {
			t.Errorf("a failed comparison left %s holding %d files", d, len(left))
		}
	}
}

// A handler that can't take files (protocol 1.0) is handed the bytes, as before.
func TestCompareFileHandsBytesToAHandlerThatTakesNoFiles(t *testing.T) {
	ownCache(t)
	repo := gitRepo(t, map[string]string{"model.echo": "one\n"}, map[string]string{"model.echo": "two\n"})
	fc, err := compareEcho(t, repo, revision(t, repo, "HEAD~1"), revision(t, repo, "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if string(fc.Base) != "one\n" || string(fc.Head) != "two\n" || fc.OnDisk() {
		t.Fatalf("got bytes %q/%q, on disk %v", fc.Base, fc.Head, fc.OnDisk())
	}
}
