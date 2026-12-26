package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/handler"
	"github.com/forgehubproject/forge/internal/lfstest"
	"github.com/spf13/cobra"
)

// ── forge#67: diffs, history and the merge tool read Git LFS files ──────────

// newLFSHandledRepo is a clone of a remote that keeps .unit files in Git LFS and
// claims them with the stub handler, which echoes the bytes it is handed. The
// file is "v1" then "v2"; the clone has only v2 downloaded, as git clone leaves
// it. It returns the remote and the clone, and chdirs into the clone.
func newLFSHandledRepo(t *testing.T) (remote, clone string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub handler is a POSIX shell script")
	}
	installStubHandler(t)
	lfstest.Setup(t)
	remote, _ = lfstest.Remote(t, "*.unit",
		map[string]string{".forge/formats": ".unit\n", "asset.unit": "v1"},
		map[string]string{"asset.unit": "v2"})
	clone = lfstest.Clone(t, remote)
	t.Chdir(clone)
	return remote, clone
}

func TestDiffAndShowReadGitLFSFiles(t *testing.T) {
	_, clone := newLFSHandledRepo(t)
	lfstest.Write(t, filepath.Join(clone, "asset.unit"), "v3")
	pointer := b64(lfstest.Pointer("v1"))

	cases := []struct {
		name       string
		cmd        func() *cobra.Command
		args       []string
		base, head string
	}{
		{"forge diff, the working tree against HEAD", diffCmd, []string{"--", "asset.unit"}, "v2", "v3"},
		{"forge diff, revision to revision", diffCmd, []string{"HEAD~1..HEAD", "--", "asset.unit"}, "v1", "v2"},
		{"forge show", showCmd, []string{"HEAD", "--", "asset.unit"}, "v1", "v2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runForge(t, c.cmd(), c.args...)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			mustContain(t, out, b64(c.base), b64(c.head))
			mustNotContain(t, out, pointer, b64(lfstest.Pointer("v2")))
		})
	}
}

// The command ForgeHub's Tier L panel gives gets as far as the renderer — the
// file was read — and with git-lfs unable to get it, stops at the reason.
func TestDiffWebReadsGitLFSFiles(t *testing.T) {
	remote, _ := newLFSHandledRepo(t)

	out, err := runForge(t, diffCmd(), "--web", "--no-open", "HEAD~1..HEAD", "--", "asset.unit")
	if err == nil || !strings.Contains(err.Error(), "renderer") {
		t.Fatalf("want the run to reach renderer resolution, got %v\n%s", err, out)
	}

	lfstest.DropLocalObjects(t, ".") // forget what the first run downloaded
	lfstest.DropRemoteObjects(t, remote)
	out, err = runForge(t, diffCmd(), "--web", "--no-open", "HEAD~1..HEAD", "--", "asset.unit")
	if err == nil || !strings.Contains(err.Error(), "asset.unit at HEAD~1 is stored in Git LFS (2 B)") {
		t.Fatalf("want the LFS reason, got %v\n%s", err, out)
	}
}

// One file git-lfs cannot get is reported, with its size and the fix, and the
// rest of the diff goes on. Its pointer never reaches the handler.
func TestDiffReportsAGitLFSFileItCannotGet(t *testing.T) {
	newLFSHandledRepo(t)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")

	out, err := runForge(t, diffCmd(), "HEAD~1", "HEAD", "--", "asset.unit")
	if err == nil {
		t.Fatalf("a file that cannot be read is a failure\n%s", out)
	}
	mustContain(t, out, "asset.unit at HEAD~1 is stored in Git LFS (2 B)", "GIT_LFS_SKIP_SMUDGE")
	mustNotContain(t, out, "payload")
}

// recordingHandler merges to a fixed result and keeps what it was handed.
type recordingHandler struct {
	stubHandler
	got []string
}

func (r *recordingHandler) Merge(base, ours, theirs handler.Blob) (handler.Blob, *handler.ConflictInfo, error) {
	r.got = []string{string(base), string(ours), string(theirs)}
	return r.stubHandler.Merge(base, ours, theirs)
}

// git hands a merge driver pointers for a file kept in Git LFS. forge merges the
// files they stand for and writes the result back as a pointer, with the file in
// the local store, since git stores what the driver writes as the merged blob.
func TestMergeFileMergesGitLFSFiles(t *testing.T) {
	lfstest.Setup(t)
	_, work := lfstest.Remote(t, "*.unit",
		map[string]string{"model.unit": "base"},
		map[string]string{"model.unit": "ours"},
		map[string]string{"model.unit": "theirs"})
	t.Chdir(work)

	for _, conflicts := range []bool{false, true} {
		dir := t.TempDir()
		args := []string{filepath.Join(dir, ".merge_file_b"), filepath.Join(dir, ".merge_file_o"), filepath.Join(dir, ".merge_file_t"), "model.unit"}
		for i, side := range []string{"base", "ours", "theirs"} {
			lfstest.Write(t, args[i], lfstest.Pointer(side))
		}
		h := &recordingHandler{stubHandler: stubHandler{ext: ".unit", result: "merged"}}
		if conflicts {
			h.conflicts = []handler.SemanticConflict{{Path: "nodes/0", Ours: "a", Theirs: "b"}}
		}
		reg := handler.NewRegistry()
		reg.Register(h)

		conflicted, err := mergeFile(reg, args)
		if err != nil {
			t.Fatal(err)
		}
		if conflicted != conflicts {
			t.Fatalf("conflicted = %v, want %v", conflicted, conflicts)
		}
		if strings.Join(h.got, ",") != "base,ours,theirs" {
			t.Fatalf("the handler was handed %q", h.got)
		}
		if got, _ := os.ReadFile(args[1]); string(got) != lfstest.Pointer("merged") {
			t.Fatalf("the driver wrote %q, want the merged file's pointer", got)
		}
		if !lfstest.Stored(t, work, "merged") {
			t.Fatal("the merged file should be in the local store")
		}
		if conflicts {
			// The merge tool applies choices to the incoming file, so the sidecar
			// carries that file and not its pointer.
			raw, err := os.ReadFile("model.unit.forge-conflict")
			if err != nil {
				t.Fatal(err)
			}
			var sc handler.ConflictSidecar
			if err := json.Unmarshal(raw, &sc); err != nil {
				t.Fatal(err)
			}
			if theirs, _ := base64.StdEncoding.DecodeString(sc.TheirsB64); string(theirs) != "theirs" {
				t.Fatalf("the sidecar holds %q", theirs)
			}
		}
	}
}

// git line-merges two pointers when both sides changed a file kept in Git LFS,
// which is a conflict over the pointer text. forge mergetool merges the files
// the index's stages stand for, and writes the merged file to the working tree,
// where `git add` stores it in Git LFS again.
func TestMergetoolMergesTheGitLFSFilesOfAConflict(t *testing.T) {
	lfstest.Setup(t)
	_, work := lfstest.Remote(t, "*.unit", map[string]string{"model.unit": "base"})
	t.Chdir(work)
	lfstest.Git(t, work, "checkout", "--quiet", "-b", "side")
	lfstest.Write(t, "model.unit", "theirs")
	lfstest.Git(t, work, "commit", "--quiet", "-am", "side")
	lfstest.Git(t, work, "checkout", "--quiet", "main")
	lfstest.Write(t, "model.unit", "ours")
	lfstest.Git(t, work, "commit", "--quiet", "-am", "main")
	if err := exec.Command("git", "merge", "--quiet", "side").Run(); err == nil {
		t.Fatal("the merge should conflict")
	}

	for stage, want := range map[int]string{1: "base", 2: "ours", 3: "theirs"} {
		if got, err := readStage("model.unit", stage); err != nil || string(got) != want {
			t.Fatalf("stage %d read %q, %v", stage, got, err)
		}
	}

	h := &recordingHandler{stubHandler: stubHandler{ext: ".unit", result: "merged"}}
	if err := runSemanticMergeFromIndex("model.unit", h); err != nil {
		t.Fatal(err)
	}
	if strings.Join(h.got, ",") != "base,ours,theirs" {
		t.Fatalf("the handler was handed %q", h.got)
	}
	if got, _ := os.ReadFile("model.unit"); string(got) != "merged" {
		t.Fatalf("the working tree holds %q", got)
	}
	lfstest.Git(t, work, "add", "model.unit")
	if got := lfstest.Git(t, work, "show", ":model.unit"); got != lfstest.Pointer("merged") {
		t.Fatalf("git add should store the merged file in Git LFS, the index holds %q", got)
	}
}
