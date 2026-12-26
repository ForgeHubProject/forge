package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/forgehubproject/forge/internal/handler"
	"github.com/forgehubproject/forge/internal/lfstest"
	gogit "github.com/go-git/go-git/v5"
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

// ── forge#68: forge clone gets Git LFS files; forge lfs is git lfs ──────────

// newLFSRemote is a remote keeping .bin files in Git LFS: big.bin is "v1" then
// "version 2", next to a plain file.
func newLFSRemote(t *testing.T) (remote, work string) {
	t.Helper()
	lfstest.Setup(t)
	return lfstest.Remote(t, "*.bin",
		map[string]string{"big.bin": "v1", "notes.txt": "notes\n"},
		map[string]string{"big.bin": "version 2", "art/small.bin": "abc"})
}

func forgeClone(t *testing.T, remote string) (dest, out string) {
	t.Helper()
	dest = filepath.Join(t.TempDir(), "clone")
	out, err := runForge(t, cloneCmd(), remote, dest)
	if err != nil {
		t.Fatalf("forge clone: %v\n%s", err, out)
	}
	return dest, out
}

func readT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// forge clone ends where git clone does: the files, not their pointers, a clean
// status, and a clone git-lfs has set up — later pulls and checkouts keep the
// files as files.
func TestCloneChecksOutGitLFSFilesAsGitCloneDoes(t *testing.T) {
	remote, work := newLFSRemote(t)
	dest, out := forgeClone(t, remote)
	mustNotContain(t, out, "Git LFS")

	gitClone := lfstest.Clone(t, remote)
	for _, p := range []string{"big.bin", "art/small.bin", "notes.txt", ".gitattributes"} {
		if got, want := readT(t, filepath.Join(dest, p)), readT(t, filepath.Join(gitClone, p)); got != want {
			t.Errorf("%s: forge clone has %q, git clone %q", p, got, want)
		}
	}
	if got := readT(t, filepath.Join(dest, "big.bin")); got != "version 2" {
		t.Fatalf("big.bin is %q", got)
	}
	if st := lfstest.Git(t, dest, "status", "--porcelain"); st != "" {
		t.Fatalf("the clone should be clean, status:\n%s", st)
	}
	if _, err := os.Stat(filepath.Join(dest, ".git", "hooks", "pre-push")); err != nil {
		t.Fatalf("git-lfs's pre-push hook, which uploads LFS files on push, is missing: %v", err)
	}

	lfstest.Write(t, filepath.Join(work, "big.bin"), "version 3")
	lfstest.Git(t, work, "commit", "--quiet", "-am", "three")
	lfstest.Git(t, work, "push", "--quiet", "origin", "main")
	t.Chdir(dest)
	if out, err := runForge(t, pullCmd(), "--quiet"); err != nil {
		t.Fatalf("forge pull: %v\n%s", err, out)
	}
	if got := readT(t, "big.bin"); got != "version 3" {
		t.Fatalf("after forge pull big.bin is %q", got)
	}
	if out, err := runForge(t, checkoutCmdT(), "--quiet", "HEAD~2"); err != nil {
		t.Fatalf("forge checkout: %v\n%s", err, out)
	}
	if got := readT(t, "big.bin"); got != "v1" {
		t.Fatalf("after forge checkout big.bin is %q", got)
	}
}

// checkoutCmdT is forge checkout, standing alone: a subcommand's Execute runs
// the root command, with the test binary's own arguments.
func checkoutCmdT() *cobra.Command { return gitPassthrough("checkout", "") }

func TestCloneHonoursGitLFSSkipSmudge(t *testing.T) {
	remote, _ := newLFSRemote(t)
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "1")
	dest, out := forgeClone(t, remote)

	if got := readT(t, filepath.Join(dest, "big.bin")); got != lfstest.Pointer("version 2") {
		t.Fatalf("big.bin should be left a pointer, is %q", got)
	}
	mustContain(t, out, "2 files in this repository are kept in Git LFS (12 B in all)", "GIT_LFS_SKIP_SMUDGE is set", "forge lfs pull")

	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	t.Chdir(dest)
	if out, err := runForge(t, lfsCmdT(), "pull"); err != nil {
		t.Fatalf("forge lfs pull: %v\n%s", err, out)
	}
	if got := readT(t, "big.bin"); got != "version 2" {
		t.Fatalf("after forge lfs pull big.bin is %q", got)
	}
}

func lfsCmdT() *cobra.Command { return gitPassthrough("lfs", "") }

// Without git-lfs the clone still succeeds, and says what is missing and how to
// get it.
func TestCloneWithoutGitLFSSaysWhatIsMissing(t *testing.T) {
	remote, _ := newLFSRemote(t)
	lfstest.HideLFS(t)
	dest, out := forgeClone(t, remote)

	if got := readT(t, filepath.Join(dest, "big.bin")); got != lfstest.Pointer("version 2") {
		t.Fatalf("big.bin is %q", got)
	}
	if got := readT(t, filepath.Join(dest, "notes.txt")); got != "notes\n" {
		t.Fatalf("notes.txt is %q", got)
	}
	mustContain(t, out, "2 files in this repository are kept in Git LFS (12 B in all)", "git-lfs is not installed",
		"https://git-lfs.com", "git lfs install", "forge lfs pull")
}

// git-lfs installed but never set up for git leaves pointers in git clone too;
// forge says how to set it up.
func TestCloneWithGitLFSNotSetUpSaysHowToSetItUp(t *testing.T) {
	remote, _ := newLFSRemote(t)
	lfstest.Git(t, t.TempDir(), "lfs", "uninstall", "--skip-repo")
	dest, out := forgeClone(t, remote)

	if got := readT(t, filepath.Join(dest, "big.bin")); got != lfstest.Pointer("version 2") {
		t.Fatalf("big.bin is %q", got)
	}
	mustContain(t, out, "git-lfs is installed but not set up", "git lfs install", "forge lfs pull")
}

func TestCloneOfARepositoryWithoutGitLFSSaysNothingAboutIt(t *testing.T) {
	lfstest.Setup(t)
	remote, _ := lfstest.Remote(t, "*.bin", map[string]string{"notes.txt": "notes\n"})
	dest, out := forgeClone(t, remote)
	if got := readT(t, filepath.Join(dest, "notes.txt")); got != "notes\n" {
		t.Fatalf("notes.txt is %q", got)
	}
	mustNotContain(t, out, "Git LFS", "git-lfs")
}

// A clone from a relative path records the repository's absolute path, as git
// clone does, so git and git-lfs find it again from inside the clone.
func TestCloneFromARelativePathRecordsTheAbsolutePath(t *testing.T) {
	remote, _ := newLFSRemote(t)
	t.Chdir(filepath.Dir(remote))
	dest, _ := forgeClone(t, filepath.Base(remote))
	if got := strings.TrimSpace(lfstest.Git(t, dest, "remote", "get-url", "origin")); got != remote {
		t.Fatalf("origin is %q, want %q", got, remote)
	}
	if got := readT(t, filepath.Join(dest, "big.bin")); got != "version 2" {
		t.Fatalf("big.bin is %q", got)
	}
}

// A token given to forge clone reaches git-lfs for the clone's own server only,
// through the environment, and is not saved.
func TestLFSCloneEnvOffersTheCloneCredentialToItsServerOnly(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	opts, err := buildCloneOptions("https://forge.example.com:8443/team/repo.git", "secret-token", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env := strings.Join(lfsCloneEnv("https://forge.example.com:8443/team/repo.git", opts, "", false), "\n")
	mustContain(t, env,
		"GIT_CONFIG_KEY_1=credential.https://forge.example.com:8443.helper\nGIT_CONFIG_VALUE_1=\n",
		"GIT_CONFIG_KEY_2=credential.https://forge.example.com:8443.helper\nGIT_CONFIG_VALUE_2=!f()",
		"GIT_CONFIG_COUNT=3",
		"FORGE_CLONE_USERNAME=x-token", "FORGE_CLONE_PASSWORD=secret-token")
	// The helper's command names the variables, never the token.
	for _, line := range strings.Split(env, "\n") {
		if strings.HasPrefix(line, "GIT_CONFIG_") && strings.Contains(line, "secret-token") {
			t.Fatalf("the token is in the helper's configuration: %s", line)
		}
	}

	// What git runs for the helper answers a get, and stores nothing.
	var helper string
	for _, line := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(line, "GIT_CONFIG_VALUE_2=!"); ok {
			helper = v
		}
	}
	for verb, want := range map[string]string{"get": "username=x-token\npassword=secret-token\n", "store": ""} {
		c := exec.Command("sh", "-c", helper+" "+verb)
		c.Env = append(os.Environ(), "FORGE_CLONE_USERNAME=x-token", "FORGE_CLONE_PASSWORD=secret-token")
		got, err := c.Output()
		if err != nil || string(got) != want {
			t.Fatalf("helper %s: %q, %v", verb, got, err)
		}
	}

	ssh := lfsCloneEnv("git@forge.example.com:team/repo.git", &gogit.CloneOptions{}, "/keys/it's mine", true)
	if strings.Join(ssh, "\n") != `GIT_SSH_COMMAND=ssh -o IdentitiesOnly=yes -i '/keys/it'\''s mine'` {
		t.Fatalf("ssh env = %q", ssh)
	}
}

// forge lfs is git lfs, exit status included; so is every pass-through, with no
// cobra error line or usage text after git's own message.
func TestPassthroughsExitWithGitsStatus(t *testing.T) {
	lfstest.Setup(t)
	t.Chdir(t.TempDir())
	lfstest.Git(t, ".", "init", "--quiet")

	gitStatus := func(args ...string) int {
		err := exec.Command("git", args...).Run()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return 0
	}
	for _, args := range [][]string{{"lfs", "version"}, {"lfs", "no-such-command"}, {"branch", "-d", "no-such-branch"}} {
		out, err := runForge(t, gitPassthrough(args[0], ""), args[1:]...)
		want := gitStatus(args...)
		var got exitStatus
		switch {
		case want == 0 && err != nil:
			t.Errorf("forge %v: %v", args, err)
		case want != 0 && (!errors.As(err, &got) || int(got) != want):
			t.Errorf("forge %v: exit %v, git exits %d", args, err, want)
		}
		mustNotContain(t, out, "Error: exit status", "Usage:")
	}
}

func TestRootHasLFSPassthrough(t *testing.T) {
	for _, c := range rootCmd().Commands() {
		if c.Name() == "lfs" {
			if !c.DisableFlagParsing {
				t.Fatal("lfs must forward all flags to git lfs (DisableFlagParsing)")
			}
			return
		}
	}
	t.Fatal("rootCmd should register a `lfs` git pass-through")
}
