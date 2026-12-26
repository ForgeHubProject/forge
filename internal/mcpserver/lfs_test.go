package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/forgerepo"
	"github.com/forgehubproject/forge/internal/lfstest"
)

// newLFSConflictRepo is a repository keeping .unit files in Git LFS, where main
// and side both changed model.unit from "base", to "ours" and "theirs".
func newLFSConflictRepo(t *testing.T) string {
	t.Helper()
	lfstest.Setup(t)
	_, work := lfstest.Remote(t, "*.unit", map[string]string{"model.unit": "base"})
	lfstest.Git(t, work, "checkout", "--quiet", "-b", "side")
	lfstest.Write(t, filepath.Join(work, "model.unit"), "theirs")
	lfstest.Git(t, work, "commit", "--quiet", "-am", "side")
	lfstest.Git(t, work, "checkout", "--quiet", "main")
	lfstest.Write(t, filepath.Join(work, "model.unit"), "ours")
	lfstest.Git(t, work, "commit", "--quiet", "-am", "main")
	return work
}

func rev(t *testing.T, root, name string) forgerepo.Source {
	t.Helper()
	commit, err := forgerepo.ResolveRev(context.Background(), root, name)
	if err != nil {
		t.Fatal(err)
	}
	return forgerepo.RevisionSource(name, commit)
}

// forge_merge_preview, forge_conflicts and forge_resolve_conflict hand handlers
// the files a Git LFS pointer stands for, from history and from the index alike.
func TestMergeReadsAreGitLFSFiles(t *testing.T) {
	root := newLFSConflictRepo(t)
	s := &server{root: root}
	ctx := context.Background()

	st, why := s.previewStages(ctx, "model.unit", rev(t, root, "main~1"), rev(t, root, "main"), rev(t, root, "side"))
	if why != "" {
		t.Fatal(why)
	}
	if string(st.base) != "base" || string(st.ours) != "ours" || string(st.theirs) != "theirs" {
		t.Fatalf("the preview read %q, %q, %q", st.base, st.ours, st.theirs)
	}

	if err := exec.Command("git", "-C", root, "merge", "--quiet", "side").Run(); err == nil {
		t.Fatal("the merge should conflict")
	}
	st, err := s.indexStages(ctx, "model.unit")
	if err != nil {
		t.Fatal(err)
	}
	if string(st.base) != "base" || string(st.ours) != "ours" || string(st.theirs) != "theirs" {
		t.Fatalf("the index read %q, %q, %q", st.base, st.ours, st.theirs)
	}

	// git left the two pointers line-merged in the working tree. Once the file
	// there is the current side's again, it reads as the current side.
	if wt := s.readWorktreeState(ctx, "model.unit"); !wt.markers || wt.ours {
		t.Fatalf("the conflicted copy: %+v", wt)
	}
	if err := os.WriteFile(filepath.Join(root, "model.unit"), []byte("ours"), 0o644); err != nil {
		t.Fatal(err)
	}
	if wt := s.readWorktreeState(ctx, "model.unit"); wt.markers || !wt.ours {
		t.Fatalf("the current side's file should read as the current side: %+v", wt)
	}
}

// A side git-lfs cannot get is the reason nothing was merged, not a pointer
// handed to the handler.
func TestMergeReadsSayWhenAGitLFSFileIsMissing(t *testing.T) {
	root := newLFSConflictRepo(t)
	s := &server{root: root}
	ctx := context.Background()
	if err := exec.Command("git", "-C", root, "merge", "--quiet", "side").Run(); err == nil {
		t.Fatal("the merge should conflict")
	}
	lfstest.DropLocalObjects(t, root) // the side commits were never pushed, so nothing can be downloaded either

	if _, err := s.indexStages(ctx, "model.unit"); !forgerepo.IsLFSUnavailable(err) {
		t.Fatalf("want the LFS reason, got %v", err)
	}
	_, why := s.previewStages(ctx, "model.unit", rev(t, root, "main~1"), rev(t, root, "main"), rev(t, root, "side"))
	if !strings.Contains(why, "is stored in Git LFS") || !strings.Contains(why, "nothing was merged") {
		t.Fatalf("want the LFS reason, got %q", why)
	}
}
