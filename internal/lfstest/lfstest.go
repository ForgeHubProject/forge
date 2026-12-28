// Package lfstest builds repositories that keep files in Git LFS, for tests that
// run the real git-lfs against a remote on disk. git-lfs serves a remote given as
// a local path itself, so no server is needed.
package lfstest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Setup gives the test a git configuration of its own, set up for git-lfs as
// `git lfs install` sets one up, with nothing read from the machine's. It skips
// the test where git-lfs is not installed.
func Setup(t testing.TB) {
	t.Helper()
	if err := exec.Command("git", "lfs", "version").Run(); err != nil {
		t.Skip("git-lfs is not installed")
	}
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	Git(t, dir, "config", "--global", "user.email", "t@example.com")
	Git(t, dir, "config", "--global", "user.name", "t")
	Git(t, dir, "config", "--global", "init.defaultBranch", "main")
	Git(t, dir, "lfs", "install", "--skip-repo")
}

// Git runs git in dir and returns its output, failing the test if git fails.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// Remote creates a bare repository and a work repository that pushes to it. The
// work repository tracks pattern with Git LFS and makes one commit per map of
// path to content, in order; then everything is pushed, LFS files included. It
// returns both paths.
func Remote(t testing.TB, pattern string, commits ...map[string]string) (remote, work string) {
	t.Helper()
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	work = filepath.Join(root, "work")
	Git(t, root, "init", "--quiet", "--bare", remote)
	Git(t, root, "init", "--quiet", work)
	Git(t, work, "lfs", "track", pattern)
	for i, files := range commits {
		paths := make([]string, 0, len(files))
		for p := range files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			Write(t, filepath.Join(work, p), files[p])
		}
		Git(t, work, "add", "--all")
		Git(t, work, "commit", "--quiet", "-m", fmt.Sprintf("commit %d", i+1))
	}
	Git(t, work, "remote", "add", "origin", remote)
	Git(t, work, "push", "--quiet", "origin", "main")
	return remote, work
}

// Clone clones remote into a new directory with git, so git-lfs checks the LFS
// files out, and returns it.
func Clone(t testing.TB, remote string) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "clone")
	Git(t, filepath.Dir(dest), "clone", "--quiet", remote, dest)
	return dest
}

// Write writes a file, making its directory.
func Write(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// OID is the Git LFS object id of content: its SHA-256.
func OID(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// Pointer is the pointer git stores for content kept in Git LFS.
func Pointer(content string) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", OID(content), len(content))
}

// Stored reports whether the repository at dir holds content in its local Git
// LFS store, which is where git-lfs keeps what it has downloaded.
func Stored(t testing.TB, dir, content string) bool {
	t.Helper()
	oid := OID(content)
	_, err := os.Stat(filepath.Join(dir, ".git", "lfs", "objects", oid[:2], oid[2:4], oid))
	return err == nil
}

// DropRemoteObjects deletes the remote's Git LFS files, so anything not already
// downloaded can no longer be.
func DropRemoteObjects(t testing.TB, remote string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(remote, "lfs")); err != nil {
		t.Fatal(err)
	}
}

// DropLocalObjects deletes what the repository at dir has downloaded from Git LFS.
func DropLocalObjects(t testing.TB, dir string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(dir, ".git", "lfs", "objects")); err != nil {
		t.Fatal(err)
	}
}

// HideLFS leaves git on PATH and nothing else, so git cannot find git-lfs. It
// skips the test where git finds git-lfs anyway, in its own directory of
// commands.
func HideLFS(t testing.TB) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("hiding git-lfs needs a symlink to git")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	bin := t.TempDir()
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if exec.Command("git", "lfs", "version").Run() == nil {
		t.Skip("git finds git-lfs outside PATH here")
	}
}
