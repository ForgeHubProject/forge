package forgerepo

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/handler"
	"github.com/forgehubproject/forge/internal/lfstest"
)

const oid64 = "dde55e3cabef21891278f1952f471e11a8c6a57deb224317c17cf2d7fadc80fd"

func TestParseLFSPointer(t *testing.T) {
	valid := "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid64 + "\nsize 13\n"
	cases := []struct {
		name string
		data string
		ok   bool
		size int64
	}{
		{"a pointer", valid, true, 13},
		{"the pre-release version line", strings.Replace(valid, "git-lfs.github.com", "hawser.github.com", 1), true, 13},
		{"an extension line", strings.Replace(valid, "oid ", "ext-0-foo sha256:"+oid64+"\noid ", 1), true, 13},
		{"an empty file", "", false, 0},
		{"no size", "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid64 + "\n", false, 0},
		{"no oid", "version https://git-lfs.github.com/spec/v1\nsize 13\n", false, 0},
		{"no final newline", strings.TrimSuffix(valid, "\n"), false, 0},
		{"another version", strings.Replace(valid, "spec/v1", "spec/v2", 1), false, 0},
		{"the version not first", "oid sha256:" + oid64 + "\nversion https://git-lfs.github.com/spec/v1\nsize 13\n", false, 0},
		{"an uppercase oid", strings.Replace(valid, oid64, strings.ToUpper(oid64), 1), false, 0},
		{"a short oid", strings.Replace(valid, oid64, oid64[:40], 1), false, 0},
		{"another hash", strings.Replace(valid, "sha256:", "sha1:", 1), false, 0},
		{"a signed size", strings.Replace(valid, "size 13", "size +13", 1), false, 0},
		{"two sizes", valid + "size 14\n", false, 0},
		{"a blank line", strings.Replace(valid, "\nsize", "\n\nsize", 1), false, 0},
		{"a file that quotes a pointer", "Here is a pointer:\n" + valid, false, 0},
		{"too long to be one", valid + "ext-9-pad " + strings.Repeat("x", 1024) + "\n", false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, ok := ParseLFSPointer([]byte(c.data))
			if ok != c.ok {
				t.Fatalf("ParseLFSPointer ok = %v, want %v", ok, c.ok)
			}
			if ok && (p.OID != oid64 || p.Size != c.size) {
				t.Fatalf("got %+v", p)
			}
		})
	}
}

func TestFormatSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 13: "13 B", 999: "999 B", 1500: "1.5 kB", 4_200_000: "4.2 MB", 12_000_000_000: "12.0 GB"} {
		if got := FormatSize(n); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", n, got, want)
		}
	}
}

// echoRegistry claims .echo files with the handler that reports what it was
// handed.
func echoRegistry() *handler.Registry {
	reg := handler.NewRegistry()
	reg.Register(echoHandler{})
	return reg
}

func compareEcho(t *testing.T, repo string, base, head Source) (FileComparison, error) {
	t.Helper()
	return CompareFile(context.Background(), repo, echoRegistry(), "model.echo", base, head)
}

func revision(t *testing.T, repo, rev string) Source {
	t.Helper()
	commit, err := ResolveRev(context.Background(), repo, rev)
	if err != nil {
		t.Fatal(err)
	}
	return RevisionSource(rev, commit)
}

// A file kept in Git LFS is compared as the file, on either side and from any
// revision: a past one is downloaded once, and read from the local store after.
func TestCompareFileReadsGitLFSFiles(t *testing.T) {
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.echo",
		map[string]string{"model.echo": "first version\n"},
		map[string]string{"model.echo": "second version\n"})
	clone := lfstest.Clone(t, remote)
	lfstest.Write(t, filepath.Join(clone, "model.echo"), "work in progress\n")

	fc, err := compareEcho(t, clone, revision(t, clone, "HEAD"), WorktreeSource())
	if err != nil {
		t.Fatal(err)
	}
	if string(fc.Base) != "second version\n" || string(fc.Head) != "work in progress\n" {
		t.Fatalf("the working tree against HEAD read %q and %q", fc.Base, fc.Head)
	}

	if lfstest.Stored(t, clone, "first version\n") {
		t.Fatal("the clone should not have the first version yet: git clone downloads only what it checks out")
	}
	fc, err = compareEcho(t, clone, revision(t, clone, "HEAD~1"), revision(t, clone, "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if string(fc.Base) != "first version\n" || string(fc.Head) != "second version\n" {
		t.Fatalf("HEAD~1 against HEAD read %q and %q", fc.Base, fc.Head)
	}
	if !lfstest.Stored(t, clone, "first version\n") {
		t.Fatal("the downloaded version should be kept in the local store")
	}

	// With the remote's copies gone, the same comparison still works: it reads
	// what it downloaded the first time.
	lfstest.DropRemoteObjects(t, remote)
	fc, err = compareEcho(t, clone, revision(t, clone, "HEAD~1"), revision(t, clone, "HEAD"))
	if err != nil {
		t.Fatalf("the second comparison should read the local store: %v", err)
	}
	if string(fc.Base) != "first version\n" {
		t.Fatalf("read %q", fc.Base)
	}
}

// A pointer git-lfs left in the working tree stands for the file HEAD holds, and
// is read as that file.
func TestCompareFileReadsAPointerInTheWorkingTreeAsTheFile(t *testing.T) {
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.echo", map[string]string{"model.echo": "the file\n"})
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
	clone := lfstest.Clone(t, remote)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")

	fc, err := compareEcho(t, clone, revision(t, clone, "HEAD"), WorktreeSource())
	if err != nil {
		t.Fatal(err)
	}
	if string(fc.Base) != "the file\n" || string(fc.Head) != "the file\n" {
		t.Fatalf("read %q and %q", fc.Base, fc.Head)
	}
}

// When git-lfs cannot get the file, the comparison says why, with the size and
// what to do. The handler is never handed the pointer.
func TestCompareFileSaysWhyAGitLFSFileIsMissing(t *testing.T) {
	const old = "an earlier version\n"
	setup := func(t *testing.T) (remote, clone string) {
		lfstest.Setup(t)
		remote, _ = lfstest.Remote(t, "*.echo",
			map[string]string{"model.echo": old},
			map[string]string{"model.echo": "the latest version\n"})
		return remote, lfstest.Clone(t, remote)
	}
	cases := []struct {
		name    string
		arrange func(t *testing.T, remote, clone string)
		wants   []string
	}{
		{"downloads skipped by GIT_LFS_SKIP_SMUDGE", func(t *testing.T, _, _ string) {
			t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
		}, []string{"GIT_LFS_SKIP_SMUDGE is set", "GIT_LFS_SKIP_SMUDGE unset"}},
		{"downloads skipped by lfs.fetchexclude", func(t *testing.T, _, clone string) {
			lfstest.Git(t, clone, "config", "lfs.fetchexclude", "*.echo")
		}, []string{"lfs.fetchexclude"}},
		{"the download fails", func(t *testing.T, remote, _ string) {
			lfstest.DropRemoteObjects(t, remote)
		}, []string{"could not download it", "Error", "signed in"}},
		{"git-lfs is not installed", func(t *testing.T, _, _ string) {
			lfstest.HideLFS(t)
		}, []string{"git-lfs is not installed", "https://git-lfs.com", "git lfs install"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			remote, clone := setup(t)
			c.arrange(t, remote, clone)
			fc, err := compareEcho(t, clone, revision(t, clone, "HEAD~1"), revision(t, clone, "HEAD"))
			var unavailable *LFSUnavailableError
			if !errors.As(err, &unavailable) {
				t.Fatalf("want an LFSUnavailableError, got %v (diff %+v)", err, fc.Diff)
			}
			if len(fc.Diff.Changes) != 0 {
				t.Fatal("the handler was handed something")
			}
			msg := err.Error()
			for _, want := range append(c.wants, "model.echo at HEAD~1", "Git LFS (19 B)") {
				if !strings.Contains(msg, want) {
					t.Errorf("message missing %q:\n%s", want, msg)
				}
			}
		})
	}
}

// Anything that is not a pointer passes through as it is, without git-lfs.
func TestResolveLFSLeavesOtherContentAlone(t *testing.T) {
	lfstest.HideLFS(t)
	for _, data := range []string{"", "plain text\n", "version https://git-lfs.github.com/spec/v1\n"} {
		got, err := ResolveLFS(context.Background(), t.TempDir(), "f", "f", []byte(data))
		if err != nil || string(got) != data {
			t.Errorf("ResolveLFS(%q) = %q, %v", data, got, err)
		}
	}
}

func TestLFSFilesAtAndPointersLeft(t *testing.T) {
	lfstest.Setup(t)
	pointerText := "this file only quotes a pointer:\n" + lfstest.Pointer("x")
	remote, _ := lfstest.Remote(t, "*.echo", map[string]string{
		"a.echo":     "one\n",
		"dir/b.echo": "two!\n",
		"notes.txt":  pointerText,
	})
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
	clone := lfstest.Clone(t, remote)

	files, err := LFSFilesAt(context.Background(), clone, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "a.echo" || files[0].Pointer.Size != 4 || files[1].Path != "dir/b.echo" || files[1].Pointer.Size != 5 {
		t.Fatalf("LFSFilesAt = %+v", files)
	}
	if left := LFSPointersLeft(clone, files); len(left) != 2 {
		t.Fatalf("both files are pointers in a clone that skipped downloads, got %+v", left)
	}

	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	lfstest.Git(t, clone, "lfs", "pull")
	if left := LFSPointersLeft(clone, files); len(left) != 0 {
		t.Fatalf("git lfs pull checked both out, got %+v", left)
	}
}

func TestCleanLFSStoresTheFileAndReturnsItsPointer(t *testing.T) {
	lfstest.Setup(t)
	_, work := lfstest.Remote(t, "*.echo", map[string]string{"a.echo": "one\n"})
	ptr, err := CleanLFS(context.Background(), work, "a.echo", []byte("merged\n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(ptr) != lfstest.Pointer("merged\n") {
		t.Fatalf("got %q", ptr)
	}
	if !lfstest.Stored(t, work, "merged\n") {
		t.Fatal("the file should be in the local store")
	}
}
