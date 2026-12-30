package main

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/forgerepo"
	"github.com/spf13/cobra"
)

// ── issue #46: semantic diffs across history ──────────────────────────────────

// stubHandlerScript is a handler binary that echoes back the two blobs it was
// handed, base64 as it received them, so a test can assert exactly which
// version of a file forge read without depending on any real format. An absent
// side arrives as an empty blob, which the stub reports as a wholly added or
// wholly removed file — the semantics real handlers give it.
const stubHandlerScript = `#!/bin/sh
input=$(cat)
base=$(printf '%s' "$input" | sed -n 's/.*"base":"\([^"]*\)".*/\1/p')
head=$(printf '%s' "$input" | sed -n 's/.*"head":"\([^"]*\)".*/\1/p')
kind=modified
if [ -z "$base" ]; then kind=added; fi
if [ -z "$head" ]; then kind=removed; fi
printf '{"version":"1.0","format":"unit-stub","changes":[{"path":"payload","kind":"%s","label":"payload","before":"%s","after":"%s"}]}\n' "$kind" "$base" "$head"
`

// failingHandlerScript is a handler binary that refuses every diff, as a real one
// does when it cannot parse the bytes it was handed.
const failingHandlerScript = `#!/bin/sh
cat >/dev/null
echo '{"error":"cannot parse"}' >&2
exit 1
`

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// installStubHandler puts a handler for ".unit" under a temp HOME, so the
// registry resolves it exactly as it resolves a downloaded one.
func installStubHandler(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	plugins := filepath.Join(home, ".forge", "plugins")
	if err := os.MkdirAll(plugins, 0755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(plugins, "forge-handler-unit-stub")
	if err := os.WriteFile(binary, []byte(stubHandlerScript), 0755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, binary+".json", `{"id":"unit-stub","build":"test","formats":[".unit"]}`)
}

// newBrokenRepo builds on newHistoryRepo with a second handler, for ".broken",
// that fails on every file it is handed. It commits one such file and leaves both
// it and the handled file changed in the working tree, so a report covers a path
// that fails and a path that does not. It returns the repo root.
func newBrokenRepo(t *testing.T) string {
	t.Helper()
	repo := newHistoryRepo(t)

	plugins := filepath.Join(os.Getenv("HOME"), ".forge", "plugins")
	binary := filepath.Join(plugins, "forge-handler-unit-broken")
	if err := os.WriteFile(binary, []byte(failingHandlerScript), 0755); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, binary+".json", `{"id":"unit-broken","build":"test","formats":[".broken"]}`)

	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n.broken\n")
	writeFileT(t, filepath.Join(repo, "asset.broken"), "v1")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "three")
	writeFileT(t, filepath.Join(repo, "asset.broken"), "v2")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v4")
	return repo
}

// newHistoryRepo builds a repo with two commits over one handled file and one
// plain file, plus a file added and a file deleted by the second commit, and
// leaves an uncommitted third version of the handled file in the working tree.
// It returns the repo root and chdirs into it, as the commands expect.
func newHistoryRepo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	installStubHandler(t)

	repo := t.TempDir()
	gitT(t, repo, "init", "-b", "main", repo)
	gitT(t, repo, "config", "user.email", "t@example.com")
	gitT(t, repo, "config", "user.name", "t")

	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v1")
	writeFileT(t, filepath.Join(repo, "removed.unit"), "gone")
	writeFileT(t, filepath.Join(repo, "notes.txt"), "line1\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "one")

	writeFileT(t, filepath.Join(repo, "asset.unit"), "v2")
	writeFileT(t, filepath.Join(repo, "added.unit"), "new")
	writeFileT(t, filepath.Join(repo, "notes.txt"), "line1\nline2\n")
	if err := os.Remove(filepath.Join(repo, "removed.unit")); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "two")

	writeFileT(t, filepath.Join(repo, "asset.unit"), "v3")

	t.Chdir(repo)
	return repo
}

// newRenameRepo builds a repo whose second commit is nothing but two renames —
// one handled file, one plain — with not a byte of either file changed. It
// returns the repo root and chdirs into it.
func newRenameRepo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	installStubHandler(t)

	repo := t.TempDir()
	gitT(t, repo, "init", "-b", "main", repo)
	gitT(t, repo, "config", "user.email", "t@example.com")
	gitT(t, repo, "config", "user.name", "t")

	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n")
	writeFileT(t, filepath.Join(repo, "before.unit"), "v1")
	writeFileT(t, filepath.Join(repo, "notes.txt"), "line1\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "one")

	gitT(t, repo, "mv", "before.unit", "after.unit")
	gitT(t, repo, "mv", "notes.txt", "moved.txt")
	gitT(t, repo, "commit", "-m", "two")

	t.Chdir(repo)
	return repo
}

// A rename is two paths, and forge compares one path at a time: a rename git
// collapsed into a single record naming its destination was compared against a
// base side that has no such path and so reported as a file created out of
// nothing, however unchanged its bytes, while the source it came from was never
// listed and so never reported gone.
func TestRenameReportsBothPathsAndNoInventedContent(t *testing.T) {
	newRenameRepo(t)

	out, err := runForge(t, showCmd(), "HEAD")
	if err != nil {
		t.Fatalf("forge show HEAD: %v\n%s", err, out)
	}
	mustContain(t, out,
		"4 files changed", // both halves of both renames
		"before.unit", "after.unit",
		"- [payload] "+b64("v1"), // the handled file left one path ...
		"+ [payload] "+b64("v1"), // ... and arrived at the other, unchanged
		"notes.txt", "moved.txt",
		"+0 -1", "+1 -0", // what git counts for the plain file, both ways
	)
	mustNotContain(t, out, "not in")

	out, err = runForge(t, diffCmd(), "HEAD~1", "HEAD")
	if err != nil {
		t.Fatalf("forge diff HEAD~1 HEAD: %v\n%s", err, out)
	}
	mustContain(t, out,
		"- [payload] "+b64("v1"), "+ [payload] "+b64("v1"),
		"deleted file", "new file", // git's own text diff, for the path it claims
	)
	mustNotContain(t, out, "not in")
}

// newNestedRepo makes a repository inside another and returns the two commits it
// holds. Its objects live in its own store — which is what makes a gitlink
// pointing at them unreadable as an object from the outer repository, exactly as
// a submodule's are.
func newNestedRepo(t *testing.T, path string) (first, second string) {
	t.Helper()
	gitT(t, filepath.Dir(path), "init", "-b", "main", path)
	gitT(t, path, "config", "user.email", "t@example.com")
	gitT(t, path, "config", "user.name", "t")

	writeFileT(t, filepath.Join(path, "f.txt"), "v1")
	gitT(t, path, "add", "-A")
	gitT(t, path, "commit", "-m", "nested one")
	first = gitOutputT(t, path, "rev-parse", "HEAD")

	writeFileT(t, filepath.Join(path, "f.txt"), "v2")
	gitT(t, path, "add", "-A")
	gitT(t, path, "commit", "-m", "nested two")
	second = gitOutputT(t, path, "rev-parse", "HEAD")
	return first, second
}

// newGitlinkRepo builds a repo whose last two commits pin two nested
// repositories — the gitlink entry git records a submodule as — at one commit and
// then the next, and leaves both nested checkouts back at the first, so the
// pointers differ from HEAD in the working tree too. One gitlink is named for a
// format the handler claims, to cover a path that resolves to a handler with no
// bytes to hand it. It returns the repo root and chdirs into it.
func newGitlinkRepo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	installStubHandler(t)

	repo := t.TempDir()
	gitT(t, repo, "init", "-b", "main", repo)
	gitT(t, repo, "config", "user.email", "t@example.com")
	gitT(t, repo, "config", "user.name", "t")
	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-m", "one")

	links := []struct{ path, first, second string }{{path: "inner"}, {path: "pinned.unit"}}
	for i, l := range links {
		links[i].first, links[i].second = newNestedRepo(t, filepath.Join(repo, l.path))
	}
	// The entries are written straight into the index: `git submodule add` would
	// need a transport to clone the nested repository through, and the entry is
	// all a gitlink amounts to here.
	for _, bump := range []bool{false, true} {
		for _, l := range links {
			commit := l.first
			if bump {
				commit = l.second
			}
			gitT(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+commit+","+l.path)
		}
		gitT(t, repo, "commit", "-m", "pin the nested repositories")
	}
	for _, l := range links {
		gitT(t, filepath.Join(repo, l.path), "checkout", "--detach", l.first)
	}

	t.Chdir(repo)
	return repo
}

// newEmptyRepo builds a repository with no commits: the handler is installed and
// one handled file is on disk, but there is no HEAD for anything to compare
// against. It returns the repo root and chdirs into it.
func newEmptyRepo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	installStubHandler(t)

	repo := t.TempDir()
	gitT(t, repo, "init", "-b", "main", repo)
	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".unit\n")
	writeFileT(t, filepath.Join(repo, "asset.unit"), "v1")

	t.Chdir(repo)
	return repo
}

// runForge executes one command in the current directory and captures
// everything it writes, including the output of the git subprocesses it
// delegates to.
func runForge(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	cmd.SetArgs(args)
	cmd.SetOut(f)
	cmd.SetErr(f)
	runErr := cmd.Execute()
	os.Stdout, os.Stderr = stdout, stderr
	f.Close()

	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(out), runErr
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("output missing %q; got:\n%s", w, out)
		}
	}
}

func mustNotContain(t *testing.T, out string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(out, u) {
			t.Errorf("output should not contain %q; got:\n%s", u, out)
		}
	}
}

func TestDiffRevisionMatrix(t *testing.T) {
	newHistoryRepo(t)

	cases := []struct {
		name       string
		args       []string
		base, head string
	}{
		{"working tree against HEAD", []string{"asset.unit"}, "v2", "v3"},
		{"working tree against a revision", []string{"HEAD~1", "asset.unit"}, "v1", "v3"},
		{"revision to revision", []string{"HEAD~1", "HEAD", "asset.unit"}, "v1", "v2"},
		{"two-dot range", []string{"HEAD~1..HEAD", "asset.unit"}, "v1", "v2"},
		{"explicit path separator", []string{"HEAD~1", "HEAD", "--", "asset.unit"}, "v1", "v2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runForge(t, diffCmd(), c.args...)
			if err != nil {
				t.Fatalf("forge diff %v: %v\n%s", c.args, err, out)
			}
			mustContain(t, out, "payload", b64(c.base), b64(c.head))
		})
	}
}

func TestDiffFileAbsentAtOneSide(t *testing.T) {
	newHistoryRepo(t)

	// Added by the head revision: the handler sees an empty base, so the file
	// reads as wholly added.
	out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", "added.unit")
	if err != nil {
		t.Fatalf("forge diff: %v\n%s", err, out)
	}
	mustContain(t, out, "+ [payload] "+b64("new"))

	// Deleted by the head revision: an empty head, so wholly removed.
	out, err = runForge(t, diffCmd(), "HEAD~1", "HEAD", "removed.unit")
	if err != nil {
		t.Fatalf("forge diff: %v\n%s", err, out)
	}
	mustContain(t, out, "- [payload] "+b64("gone"))
}

// A path neither side knows is reported for that path alone: the rest of the
// command still runs.
func TestDiffFileAbsentAtBothSidesReportsAndContinues(t *testing.T) {
	newHistoryRepo(t)

	out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", "ghost.unit", "asset.unit")
	if err != nil {
		t.Fatalf("an unknown path must not fail the command: %v\n%s", err, out)
	}
	mustContain(t, out, "ghost.unit: not in HEAD~1 or HEAD", b64("v1"), b64("v2"))
}

// A third revision cannot be absorbed: git gives three or more a meaning of its
// own, so comparing the first two and dropping the rest would report a
// comparison nobody asked for while exiting zero. It is refused however it
// arrives — a third revision is read as the revision it is, not as a path,
// whether or not the caller typed "--".
func TestDiffRefusesMoreThanTwoRevisions(t *testing.T) {
	newHistoryRepo(t)

	for _, args := range [][]string{
		{"HEAD~1", "HEAD", "HEAD~1", "--", "asset.unit"},
		{"HEAD~1", "HEAD", "HEAD~1", "HEAD", "--", "asset.unit"},
		{"HEAD~1", "HEAD", "HEAD~1", "--"},
		{"--web", "--no-open", "HEAD~1", "HEAD", "HEAD~1", "--", "asset.unit"},
		{"HEAD~1", "HEAD", "HEAD~1", "notes.txt"},
		{"HEAD~1", "HEAD", "HEAD~1", "HEAD", "notes.txt"},
		{"HEAD~1", "HEAD", "HEAD~1"},
		{"HEAD~1..HEAD", "HEAD~1"},
		{"--web", "--no-open", "HEAD~1", "HEAD", "HEAD~1", "notes.txt"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := runForge(t, diffCmd(), args...)
			if err == nil || !strings.Contains(err.Error(), "at most two revisions") {
				t.Fatalf("expected a refusal, got: %v\n%s", err, out)
			}
			// It must refuse rather than compare some other pair of sources.
			mustNotContain(t, out, "payload", "--- a/")
		})
	}
}

// A revision that arrives after a path is refused too, in every position: kept
// as a path the working tree lacks it would compare only the arguments before it
// — a pair the caller did not ask for — and report the revision forge resolves as
// missing, at exit zero, where git refuses outright. "--" is how a caller says a
// revision's name was meant as a path.
func TestRefusesARevisionAfterAPath(t *testing.T) {
	newHistoryRepo(t)

	for _, args := range [][]string{
		{"notes.txt", "HEAD~1"},
		{"HEAD~1", "notes.txt", "HEAD"},
		{"HEAD~1", "HEAD", "notes.txt", "HEAD~1"},
		{"--web", "--no-open", "notes.txt", "HEAD~1"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := runForge(t, diffCmd(), args...)
			if err == nil || !strings.Contains(err.Error(), "revisions must come before paths") {
				t.Fatalf("expected a refusal, got: %v\n%s", err, out)
			}
			mustNotContain(t, out, "payload", "--- a/", "not in")
		})
	}

	// forge show reads its arguments the same way, and dropped the trailing
	// revision without even a line to say it had.
	out, err := runForge(t, showCmd(), "HEAD", "notes.txt", "HEAD~1")
	if err == nil || !strings.Contains(err.Error(), "revisions must come before paths") {
		t.Fatalf("expected forge show to refuse, got: %v\n%s", err, out)
	}
	mustNotContain(t, out, "payload", "--- a/")

	// After the separator the same argument is the path it was said to be, and
	// absent from both sides is reported rather than refused.
	out, err = runForge(t, diffCmd(), "--", "notes.txt", "HEAD~1")
	if err != nil {
		t.Fatalf("forge diff -- notes.txt HEAD~1: %v\n%s", err, out)
	}
	mustContain(t, out, "HEAD~1: not in HEAD or the working tree")
}

// A gitlink is an entry whose object this repository does not have — it lives in
// the nested repository's own store — so it cannot be read as a blob and no
// handler can be handed its bytes. It is present all the same, on both sides, and
// git renders the pointer change: calling it absent instead dropped every such
// entry out of the report while exiting zero.
func TestDiffGitlinkIsPresentAndDiffedByGit(t *testing.T) {
	repo := newGitlinkRepo(t)
	head := gitOutputT(t, repo, "rev-parse", "HEAD")

	if got := forgerepo.SourceEntry(context.Background(), repo, forgerepo.RevisionSource("HEAD", head), "inner"); got != "commit" {
		t.Errorf("forgerepo.SourceEntry for a gitlink = %q, want \"commit\"", got)
	}

	for _, path := range []string{"inner", "pinned.unit"} {
		t.Run(path, func(t *testing.T) {
			basePin := gitOutputT(t, repo, "rev-parse", "HEAD~1:"+path)
			headPin := gitOutputT(t, repo, "rev-parse", "HEAD:"+path)

			out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", path)
			if err != nil {
				t.Fatalf("forge diff HEAD~1 HEAD %s: %v\n%s", path, err, out)
			}
			mustContain(t, out, "Subproject commit "+basePin, "Subproject commit "+headPin)
			// No bytes reached a handler, so nothing may be reported as semantics.
			mustNotContain(t, out, "not in", "payload")

			// Against the working tree, where the nested checkout is back at the
			// commit the parent pinned.
			out, err = runForge(t, diffCmd(), "--", path)
			if err != nil {
				t.Fatalf("forge diff -- %s: %v\n%s", path, err, out)
			}
			mustContain(t, out, "Subproject commit "+headPin)
			mustNotContain(t, out, "not in", "payload")
		})
	}

	out, err := runForge(t, showCmd(), "HEAD")
	if err != nil {
		t.Fatalf("forge show HEAD: %v\n%s", err, out)
	}
	// git counts a pointer change as one line replaced, and forge reports what git
	// counts for anything it cannot diff semantically.
	mustContain(t, out, "2 files changed", "inner", "pinned.unit", "+1 -1")
	mustNotContain(t, out, "not in", "payload")
}

func TestDiffRejectsPathsOutsideTheRepository(t *testing.T) {
	newHistoryRepo(t)

	for _, arg := range []string{"/etc/passwd", "../elsewhere.unit"} {
		out, err := runForge(t, diffCmd(), "--", arg)
		if err == nil {
			t.Fatalf("%s should be refused; got:\n%s", arg, out)
		}
		if !strings.Contains(err.Error(), "outside the repository") {
			t.Fatalf("unexpected error for %s: %v", arg, err)
		}
	}
}

// Every shape of unresolvable revision is refused by name, not just the ones
// carrying revision syntax or a bare object id: a misspelt branch read as a path
// would compare the wrong pair of sources and still exit zero.
func TestDiffBadRevisionNamesIt(t *testing.T) {
	repo := newHistoryRepo(t)
	gitT(t, repo, "branch", "basex")

	cases := []struct {
		args []string
		bad  string
	}{
		{[]string{"HEAD~99"}, "HEAD~99"},
		{[]string{"deadbeef1234567"}, "deadbeef1234567"},
		{[]string{"basxe"}, "basxe"},               // a misspelt branch
		{[]string{"nosuchref123"}, "nosuchref123"}, // ... whatever it is made of
		{[]string{"basxe", "asset.unit"}, "basxe"}, // ... with a path after it
		{[]string{"HEAD~1", "basxe"}, "basxe"},     // ... on the head side
		{[]string{"basxe..HEAD"}, "basxe..HEAD"},   // ... or inside a range
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) {
			out, err := runForge(t, diffCmd(), c.args...)
			if err == nil || !strings.Contains(err.Error(), "not a valid revision: "+c.bad) {
				t.Fatalf("expected a clean error naming %s, got: %v\n%s", c.bad, err, out)
			}
			// It must refuse instead of comparing some other pair of sources.
			mustNotContain(t, out, "payload", "--- a/")
		})
	}
}

// A path the working tree does not have — deleted, or only ever in history — is
// indistinguishable from a misspelt revision, so forge refuses it as git does
// and the separator is how the caller says a path was meant.
func TestDiffAbsentPathNeedsSeparator(t *testing.T) {
	newHistoryRepo(t)

	_, err := runForge(t, diffCmd(), "removed.unit")
	if err == nil {
		t.Fatal("a path the working tree does not have must be refused without \"--\"")
	}
	mustContain(t, err.Error(), "not a valid revision: removed.unit", "--")

	out, err := runForge(t, diffCmd(), "HEAD~1", "--", "removed.unit")
	if err != nil {
		t.Fatalf("forge diff HEAD~1 -- removed.unit: %v\n%s", err, out)
	}
	mustContain(t, out, "- [payload] "+b64("gone"))
}

// A repository with no commits has no HEAD, so a revision argument cannot
// resolve there either and is refused rather than quietly reread as a path. What
// forge does compare against is named for what it is, since that name is printed.
func TestDiffEmptyRepository(t *testing.T) {
	newEmptyRepo(t)

	_, err := runForge(t, diffCmd(), "HEAD")
	if err == nil || !strings.Contains(err.Error(), "not a valid revision: HEAD") {
		t.Fatalf("expected HEAD to be refused where there are no commits, got: %v", err)
	}

	// With nothing to compare against, the working tree reads as wholly added.
	out, err := runForge(t, diffCmd())
	if err != nil {
		t.Fatalf("forge diff: %v\n%s", err, out)
	}
	mustContain(t, out, "+ [payload] "+b64("v1"))

	out, err = runForge(t, diffCmd(), "--", "ghost.unit")
	if err != nil {
		t.Fatalf("forge diff -- ghost.unit: %v\n%s", err, out)
	}
	mustContain(t, out, "ghost.unit: not in an empty repository or the working tree")
	mustNotContain(t, out, "nothing")
}

// An argument that is both a branch and a file can only be disambiguated by the
// caller, so forge refuses it exactly as git does.
func TestDiffAmbiguousArgumentDemandsSeparator(t *testing.T) {
	repo := newHistoryRepo(t)
	gitT(t, repo, "branch", "asset.unit")

	_, err := runForge(t, diffCmd(), "asset.unit")
	if err == nil {
		t.Fatal("an argument that is both a revision and a file must be refused")
	}
	mustContain(t, err.Error(), "ambiguous argument", "--")

	// With the separator it is unambiguously a path.
	out, err := runForge(t, diffCmd(), "--", "asset.unit")
	if err != nil {
		t.Fatalf("forge diff -- asset.unit: %v\n%s", err, out)
	}
	mustContain(t, out, "payload", b64("v3"))
}

// A path no handler claims still diffs — through git's text diff, so mixed
// revisions stay useful rather than silently partial.
func TestDiffFallsBackToTextForUnhandledPath(t *testing.T) {
	newHistoryRepo(t)

	out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", "notes.txt")
	if err != nil {
		t.Fatalf("forge diff: %v\n%s", err, out)
	}
	mustContain(t, out, "--- a/notes.txt", "+line2")
	mustNotContain(t, out, "payload")
}

func TestDiffWebAcceptsRevisions(t *testing.T) {
	newHistoryRepo(t)

	// No renderer is installed under the temp HOME, so the run stops at renderer
	// resolution — after the revisions resolved and the diff was computed, which
	// is what this asserts.
	_, err := runForge(t, diffCmd(), "--web", "--no-open", "HEAD~1", "HEAD", "asset.unit")
	if err == nil || !strings.Contains(err.Error(), "renderer") {
		t.Fatalf("expected --web to get as far as renderer resolution, got: %v", err)
	}

	_, err = runForge(t, diffCmd(), "--web", "--no-open", "HEAD~1", "HEAD")
	if err == nil || !strings.Contains(err.Error(), "exactly one file") {
		t.Fatalf("--web with no path should say it needs one file, got: %v", err)
	}
}

// A path the caller named whose diff failed is the command's failure: anything
// shelling out to forge and reading the status would otherwise take a diff that
// was never produced for a clean one.
func TestDiffFailedPathReachesTheExitStatus(t *testing.T) {
	newBrokenRepo(t)

	for _, args := range [][]string{
		{"asset.broken"},
		{"HEAD", "--", "asset.broken"},
		{"HEAD~1", "HEAD", "--", "asset.broken"},
		{"--", "."}, // a directory that expands onto the failing path
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := runForge(t, diffCmd(), args...)
			if err == nil {
				t.Fatalf("a failed diff must not exit zero; got:\n%s", out)
			}
			mustContain(t, out, "asset.broken")
		})
	}

	// A survey of the whole working tree still reports per file and exits zero, as
	// it did before forge diff took revisions.
	out, err := runForge(t, diffCmd())
	if err != nil {
		t.Fatalf("forge diff over the whole tree must still exit zero: %v\n%s", err, out)
	}
	mustContain(t, out, "asset.broken", b64("v4")) // the failure named, the rest still rendered
}

// forge show reports per file too, and for the same reason must not call a
// report with a missing file a success.
func TestShowFailedPathReachesTheExitStatus(t *testing.T) {
	newBrokenRepo(t)

	out, err := runForge(t, showCmd(), "HEAD")
	if err == nil {
		t.Fatalf("a failed diff must not exit zero; got:\n%s", out)
	}
	mustContain(t, out, "asset.broken")
}

func TestShowMultiFileCommit(t *testing.T) {
	repo := newHistoryRepo(t)
	head := gitOutputT(t, repo, "rev-parse", "HEAD")

	out, err := runForge(t, showCmd(), "HEAD")
	if err != nil {
		t.Fatalf("forge show HEAD: %v\n%s", err, out)
	}
	mustContain(t, out,
		head,              // the commit's own header, as git prints it
		"4 files changed", // asset/added/removed .unit plus notes.txt
		b64("v1"),         // the handled file, compared against the first parent
		b64("v2"),
		"+ [payload] "+b64("new"),
		"- [payload] "+b64("gone"),
		"notes.txt",
		"+1 -0", // the plain file is summarised, not omitted
	)
}

func TestShowRootCommit(t *testing.T) {
	repo := newHistoryRepo(t)
	root := gitOutputT(t, repo, "rev-list", "--max-parents=0", "HEAD")

	out, err := runForge(t, showCmd(), root)
	if err != nil {
		t.Fatalf("forge show <root>: %v\n%s", err, out)
	}
	// A root commit has no parent to compare against, so everything it
	// introduced reads as added.
	mustContain(t, out, "+ [payload] "+b64("v1"), "+ [payload] "+b64("gone"), "notes.txt")
}

// forge show --web renders one file's change in the commit, so it takes exactly
// one path, and one the commit changed.
func TestShowWebNeedsOneChangedFile(t *testing.T) {
	newHistoryRepo(t)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"HEAD"}, "exactly one file"},
		{[]string{"HEAD", "--", "asset.unit", "notes.txt"}, "exactly one file"},
		{[]string{"HEAD", "--", "."}, "HEAD changed 4 under ."},
		{[]string{"HEAD", "--", ".forge/formats"}, "HEAD did not change .forge/formats"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			_, err := runForge(t, showCmd(), append([]string{"--web", "--no-open"}, tc.args...)...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected an error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

// No renderer is installed under the temp HOME, so each run stops at renderer
// resolution: after the commit's sources were chosen and the diff computed.
func TestShowWebReachesTheRenderer(t *testing.T) {
	repo := newHistoryRepo(t)
	root := gitOutputT(t, repo, "rev-list", "--max-parents=0", "HEAD")

	for _, args := range [][]string{
		{"HEAD", "--", "asset.unit"},
		{"HEAD", "added.unit"},
		{"HEAD", "--", "removed.unit"},
		{root, "--", "asset.unit"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, err := runForge(t, showCmd(), append([]string{"--web", "--no-open"}, args...)...)
			if err == nil || !strings.Contains(err.Error(), "renderer") {
				t.Fatalf("expected --web to get as far as renderer resolution, got: %v", err)
			}
		})
	}
}

// What the page serves: a commit against its first parent, and a root commit
// against nothing, so a file in the root commit has no base and is wholly added.
// forge diff has no revision for that empty side; this is the command that can
// show it.
func TestShowWebServesTheCommitsOwnChange(t *testing.T) {
	repo := newHistoryRepo(t)
	renderers := filepath.Join(os.Getenv("HOME"), ".forge", "renderers")
	writeFileT(t, filepath.Join(renderers, "unit-stub.js"), "export {};\n")
	root := gitOutputT(t, repo, "rev-list", "--max-parents=0", "HEAD")

	payload := func(rev, path string) (base, head []byte, compare, diff string) {
		t.Helper()
		commit := gitOutputT(t, repo, "rev-parse", rev)
		b, h := commitSources(context.Background(), repo, rev, commit)
		p, done, err := webDiffPayload(repo, defaultRegistry(), path, b, h)
		if err != nil {
			t.Fatalf("%s %s: %v", rev, path, err)
		}
		defer done()
		return p.Base, p.Head, p.Compare, string(p.DiffJSON)
	}

	base, head, compare, diff := payload(root, "asset.unit")
	if base != nil || string(head) != "v1" {
		t.Errorf("root commit: want no base and head v1, got base %q head %q", base, head)
	}
	mustContain(t, compare, "nothing → "+root)
	mustContain(t, diff, `"kind":"added"`, b64("v1"))

	base, head, compare, diff = payload("HEAD", "asset.unit")
	if string(base) != "v1" || string(head) != "v2" {
		t.Errorf("HEAD: want its first parent's v1 against v2, got base %q head %q", base, head)
	}
	mustContain(t, compare, "HEAD^ → HEAD")
	mustContain(t, diff, `"kind":"modified"`)
}

func TestShowFiltersByPath(t *testing.T) {
	newHistoryRepo(t)

	out, err := runForge(t, showCmd(), "HEAD", "--", "notes.txt")
	if err != nil {
		t.Fatalf("forge show: %v\n%s", err, out)
	}
	mustContain(t, out, "1 file changed", "notes.txt")
	mustNotContain(t, out, "payload", "added.unit")
}

func TestShowBadRevisionNamesIt(t *testing.T) {
	newHistoryRepo(t)

	_, err := runForge(t, showCmd(), "no-such-rev")
	if err == nil || !strings.Contains(err.Error(), "not a valid revision: no-such-rev") {
		t.Fatalf("expected a clean error naming the revision, got: %v", err)
	}
}

// The per-repo opt-in decides which formats have a handler, and history is no
// exception: an extension the repo has not listed is summarised as text.
func TestShowRespectsRepoFormatOptIn(t *testing.T) {
	repo := newHistoryRepo(t)
	writeFileT(t, filepath.Join(repo, ".forge", "formats"), ".other\n")

	out, err := runForge(t, showCmd(), "HEAD")
	if err != nil {
		t.Fatalf("forge show: %v\n%s", err, out)
	}
	mustContain(t, out, "asset.unit")
	mustNotContain(t, out, "payload")
}

func TestSplitRevsAndPaths(t *testing.T) {
	repo := newHistoryRepo(t)
	gitT(t, repo, "branch", "asset.unit")

	cases := []struct {
		name        string
		args        []string
		dashAt      int
		revs, paths []string
	}{
		{"no arguments", nil, -1, nil, nil},
		{"one revision", []string{"HEAD"}, -1, []string{"HEAD"}, nil},
		{"two revisions", []string{"HEAD~1", "HEAD"}, -1, []string{"HEAD~1", "HEAD"}, nil},
		{"revision then path", []string{"HEAD", "notes.txt"}, -1, []string{"HEAD"}, []string{"notes.txt"}},
		{"path only", []string{"notes.txt"}, -1, nil, []string{"notes.txt"}},
		{"separator overrides the guess", []string{"HEAD", "asset.unit"}, 1, []string{"HEAD"}, []string{"asset.unit"}},
		{"everything after the separator is a path", []string{"HEAD"}, 0, nil, []string{"HEAD"}},
		// Once no further revision can be meant, a path no side holds is kept
		// rather than refused, so the caller reports it absent.
		{"absent path after the separator", []string{"ghost.unit"}, 0, nil, []string{"ghost.unit"}},
		{"absent path after two revisions", []string{"HEAD~1", "HEAD", "ghost.unit"}, -1,
			[]string{"HEAD~1", "HEAD"}, []string{"ghost.unit"}},
		{"absent path after a path", []string{"notes.txt", "ghost.unit"}, -1,
			nil, []string{"notes.txt", "ghost.unit"}},
		// A name on disk after the paths have begun is a path, with nothing left
		// for "--" to settle, even where it is also a branch.
		{"a branch that is also a file, after a path", []string{"notes.txt", "asset.unit"}, -1,
			nil, []string{"notes.txt", "asset.unit"}},
		// The separator is what says a revision's name was meant as a path.
		{"a revision named as a path after the separator", []string{"notes.txt", "HEAD"}, 0,
			nil, []string{"notes.txt", "HEAD"}},
		// Past the second revision a name on disk is a path with nothing left for
		// "--" to settle, so one that is also a branch needs no separator there.
		{"a branch that is also a file, after two revisions", []string{"HEAD~1", "HEAD", "asset.unit"}, -1,
			[]string{"HEAD~1", "HEAD"}, []string{"asset.unit"}},
		// The revisions come back whatever the count, with or without a separator:
		// how many are allowed is DiffSources' and runShow's to say, not this. A
		// third read as a path instead would be dropped from a comparison that
		// then reported success.
		{"three revisions before the separator", []string{"HEAD~1", "HEAD", "HEAD~1"}, 3,
			[]string{"HEAD~1", "HEAD", "HEAD~1"}, nil},
		{"three revisions and no separator", []string{"HEAD~1", "HEAD", "HEAD~1"}, -1,
			[]string{"HEAD~1", "HEAD", "HEAD~1"}, nil},
		{"three revisions then a path", []string{"HEAD~1", "HEAD", "HEAD~1", "notes.txt"}, -1,
			[]string{"HEAD~1", "HEAD", "HEAD~1"}, []string{"notes.txt"}},
		{"four revisions and no separator", []string{"HEAD~1", "HEAD", "HEAD~1", "HEAD"}, -1,
			[]string{"HEAD~1", "HEAD", "HEAD~1", "HEAD"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			revs, paths, err := forgerepo.SplitRevsAndPaths(context.Background(), repo, c.args, c.dashAt)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if strings.Join(revs, ",") != strings.Join(c.revs, ",") {
				t.Errorf("revs = %v, want %v", revs, c.revs)
			}
			if strings.Join(paths, ",") != strings.Join(c.paths, ",") {
				t.Errorf("paths = %v, want %v", paths, c.paths)
			}
		})
	}

	// While a revision is still possible, an argument that is not one and is not
	// a file either can only be a mistake, and saying which it was is the
	// caller's to do.
	for _, c := range []struct {
		name string
		args []string
	}{
		{"both a revision and a file", []string{"asset.unit"}},
		{"neither a revision nor a file", []string{"no-such-name"}},
		{"a bad head revision", []string{"HEAD~1", "no-such-name"}},
		// A revision after the paths have begun is a revision written in the wrong
		// place or a path the working tree lacks; absorbing it as an absent path
		// would compare the arguments before it and report success.
		{"a revision after a path", []string{"notes.txt", "HEAD~1"}},
		{"a revision after a revision and a path", []string{"HEAD~1", "notes.txt", "HEAD"}},
		{"a revision after two revisions and a path", []string{"HEAD~1", "HEAD", "notes.txt", "HEAD~1"}},
		{"a revision after an absent path", []string{"HEAD~1", "HEAD", "ghost.unit", "HEAD~1"}},
	} {
		if revs, paths, err := forgerepo.SplitRevsAndPaths(context.Background(), repo, c.args, -1); err == nil {
			t.Errorf("%s: %v must be refused, got revs %v paths %v", c.name, c.args, revs, paths)
		}
	}
}

func TestDiffSourcesArity(t *testing.T) {
	repo := newHistoryRepo(t)

	for _, c := range []struct {
		revs               []string
		wantBase, wantHead string
	}{
		{revs: nil, wantBase: "HEAD", wantHead: "the working tree"},
		{revs: []string{"HEAD~1"}, wantBase: "HEAD~1", wantHead: "the working tree"},
		{revs: []string{"HEAD~1", "HEAD"}, wantBase: "HEAD~1", wantHead: "HEAD"},
	} {
		base, head, err := forgerepo.DiffSources(context.Background(), repo, c.revs)
		if err != nil {
			t.Fatalf("forgerepo.DiffSources(%v): %v", c.revs, err)
		}
		if base.Name != c.wantBase || head.Name != c.wantHead {
			t.Errorf("forgerepo.DiffSources(%v) = %s → %s, want %s → %s", c.revs, base, head, c.wantBase, c.wantHead)
		}
	}

	if _, _, err := forgerepo.DiffSources(context.Background(), repo, []string{"HEAD~1", "HEAD", "HEAD~1"}); err == nil {
		t.Error("three revisions must be refused, not silently cut to two")
	}
}

func TestRepoRelPath(t *testing.T) {
	repo := newHistoryRepo(t)

	for _, c := range []struct{ in, want string }{
		{"asset.unit", "asset.unit"},
		{"./asset.unit", "asset.unit"},
		{filepath.Join(repo, "sub", "asset.unit"), "sub/asset.unit"},
	} {
		got, err := forgerepo.RelPath(repo, c.in)
		if err != nil {
			t.Fatalf("forgerepo.RelPath(%q): %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("forgerepo.RelPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	for _, in := range []string{"../escape.unit", "sub/../../escape.unit", "/etc/passwd"} {
		if got, err := forgerepo.RelPath(repo, in); err == nil {
			t.Errorf("forgerepo.RelPath(%q) = %q, want a refusal", in, got)
		}
	}
}

// gitOutputT returns the trimmed stdout of a git command, failing the test if
// git does.
func gitOutputT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := forgerepo.GitOutput(context.Background(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}
