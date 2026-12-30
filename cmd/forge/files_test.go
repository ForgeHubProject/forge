package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/fhr"
	"github.com/forgehubproject/forge/internal/forgerepo"
)

// filesHandlerScript is a handler binary that speaks FHR protocol 1.1, so it
// is handed files by path (`call`). Its diff reports what the two files held,
// and records the paths in $HOME/handed; its preview writes the input,
// uppercased, to the file it is told to.
const filesHandlerScript = `#!/bin/sh
case "$1" in
info) echo '{"id":"unit-files","formats":[".unit"],"protocol":"1.1","preview":"model/gltf-binary"}'; exit 0 ;;
call) ;;
*) echo "unknown subcommand: $1" >&2; exit 1 ;;
esac
input=$(cat)
op=$(printf '%s' "$input" | sed -n 's/.*"op":"\([^"]*\)".*/\1/p')
files=$(printf '%s' "$input" | sed -n 's/.*"files":\[\([^]]*\)\].*/\1/p')
first=$(printf '%s' "$files" | sed -n 's/^"\([^"]*\)".*/\1/p')
second=$(printf '%s' "$files" | sed -n 's/.*,"\([^"]*\)"$/\1/p')
out=$(printf '%s' "$input" | sed -n 's/.*"out":"\([^"]*\)".*/\1/p')
side() { if [ -n "$1" ]; then cat "$1"; fi; }
case "$op" in
diff)
  printf '%s\n%s\n' "$first" "$second" > "$HOME/handed"
  printf '{"result":{"version":"1.0","format":"unit-files","changes":[{"path":"payload","kind":"modified","label":"payload","before":"%s","after":"%s"}]}}\n' "$(side "$first")" "$(side "$second")"
  ;;
preview)
  tr a-z A-Z < "$first" > "$out"
  printf '{"result":{},"blobs":[%s]}\n' "$(wc -c < "$out" | tr -d ' ')"
  ;;
*) echo "{\"error\":\"no $op\"}"; exit 1 ;;
esac
`

// newFilesRepo is a repository whose ".unit" handler takes files: asset.unit
// is v1, then v2, with v3 in the working tree. It returns the repo, and
// forge's scratch directory, under the test's own cache.
func newFilesRepo(t *testing.T) (repo, scratch string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	plugins := filepath.Join(home, ".forge", "plugins")
	writeFileT(t, filepath.Join(plugins, "forge-handler-unit-files"), filesHandlerScript)
	if err := os.Chmod(filepath.Join(plugins, "forge-handler-unit-files"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(plugins, "forge-handler-unit-files.json"), `{"id":"unit-files","build":"test","formats":[".unit"]}`)
	writeFileT(t, filepath.Join(home, ".forge", "renderers", "unit-files.js"), "export {};\n")

	repo = t.TempDir()
	gitT(t, repo, "init", "-b", "main", repo)
	gitT(t, repo, "config", "user.email", "t@example.com")
	gitT(t, repo, "config", "user.name", "t")
	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v1")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "one")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v2")
	gitT(t, repo, "commit", "-am", "two")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v3")
	t.Chdir(repo)
	return repo, fhr.CallTempRoot()
}

// handed reads back the paths the stub handler was last given.
func handed(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "handed"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func leftIn(t *testing.T, scratch string) []string {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(scratch, "files-*", "*"))
	return left
}

// forge diff --web, with a handler that takes files, serves the files it handed
// the handler, and its previews from files too; once it stops, the files it
// made go and the working tree's stays.
func TestDiffWebServesFilesToAHandlerThatTakesThem(t *testing.T) {
	repo, scratch := newFilesRepo(t)
	base, err := forgerepo.ResolveRev(context.Background(), repo, "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}
	p, done, err := webDiffPayload(repo, defaultRegistry(), "asset.unit", forgerepo.RevisionSource("HEAD~1", base), forgerepo.WorktreeSource())
	if err != nil {
		t.Fatal(err)
	}
	if p.Base != nil || p.Head != nil {
		t.Fatal("the payload holds the bytes")
	}
	worktree := filepath.Join(repo, "asset.unit")
	if got := handed(t); len(got) != 2 || got[0] != p.BaseFile || got[1] != worktree || p.HeadFile != worktree {
		t.Fatalf("handed %q, payload base %q head %q", got, p.BaseFile, p.HeadFile)
	}
	if !strings.HasPrefix(p.BaseFile, scratch) {
		t.Errorf("HEAD~1's blob is at %s, not under forge's cache %s", p.BaseFile, scratch)
	}
	mustContain(t, string(p.DiffJSON), `"before":"v1"`, `"after":"v3"`)
	for file, want := range map[string]string{p.PreviewBaseFile: "V1", p.PreviewHeadFile: "V3"} {
		if b, err := os.ReadFile(file); err != nil || string(b) != want {
			t.Errorf("preview %s = %q, %v; want %q", file, b, err, want)
		}
	}

	done()
	if left := leftIn(t, scratch); len(left) != 0 {
		t.Errorf("done left %q", left)
	}
	if b, err := os.ReadFile(worktree); err != nil || string(b) != "v3" {
		t.Errorf("the working tree's file: %q, %v", b, err)
	}
}

// forge diff, with a handler that takes files, prints the change and leaves no
// file of its own behind.
func TestDiffWithAHandlerThatTakesFilesLeavesNothing(t *testing.T) {
	_, scratch := newFilesRepo(t)
	out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", "asset.unit")
	if err != nil {
		t.Fatalf("forge diff: %v\n%s", err, out)
	}
	mustContain(t, out, "v1", "v2")
	if left := leftIn(t, scratch); len(left) != 0 {
		t.Errorf("forge diff left %q", left)
	}
	out, err = runForge(t, showCmd(), "HEAD")
	if err != nil {
		t.Fatalf("forge show: %v\n%s", err, out)
	}
	mustContain(t, out, "v1", "v2")
	if left := leftIn(t, scratch); len(left) != 0 {
		t.Errorf("forge show left %q", left)
	}
}
