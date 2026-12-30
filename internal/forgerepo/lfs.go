package forgerepo

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// ── Git LFS ─────────────────────────────────────────────────────────────────────────────────────────
//
// A file kept in Git LFS is stored in git as a small pointer: the SHA-256 and
// size of the real file, which lives in git-lfs's own store. Handlers compare
// real files, so every read that hands bytes to a handler goes through
// ResolveLFS, and a pointer is either swapped for the file it stands for or
// reported as missing. It is never compared as if it were the file.

// LFSPointer is what git holds for a file kept in Git LFS.
type LFSPointer struct {
	OID  string // the file's SHA-256, lowercase hex
	Size int64  // the file's size in bytes
}

// lfsPointerMax is the largest a pointer can be. git-lfs reads nothing longer as
// a pointer, so neither does forge.
const lfsPointerMax = 1024

// ParseLFSPointer reads data as a Git LFS pointer in the spec's v1 format: a
// version line first, then "key value" lines, among them a sha256 oid and a
// size, each line ending in a newline. Anything else is not a pointer, including
// a file that only mentions one.
func ParseLFSPointer(data []byte) (LFSPointer, bool) {
	if len(data) == 0 || len(data) > lfsPointerMax || data[len(data)-1] != '\n' {
		return LFSPointer{}, false
	}
	lines := strings.Split(string(data[:len(data)-1]), "\n")
	switch lines[0] {
	case "version https://git-lfs.github.com/spec/v1", "version https://hawser.github.com/spec/v1":
	default:
		return LFSPointer{}, false
	}
	var p LFSPointer
	var haveOID, haveSize bool
	for _, line := range lines[1:] {
		key, value, ok := strings.Cut(line, " ")
		if !ok || key == "" || value == "" {
			return LFSPointer{}, false
		}
		switch key {
		case "oid":
			hex, ok := strings.CutPrefix(value, "sha256:")
			if haveOID || !ok || !isLowerHex(hex, 64) {
				return LFSPointer{}, false
			}
			p.OID, haveOID = hex, true
		case "size":
			n, err := strconv.ParseInt(value, 10, 64)
			if haveSize || err != nil || n < 0 || !isDigits(value) {
				return LFSPointer{}, false
			}
			p.Size, haveSize = n, true
		}
	}
	return p, haveOID && haveSize
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

// FormatSize writes a byte count the way people read one: 13 B, 4.2 MB, 1.2 GB.
func FormatSize(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

// LFSUnavailableError says a file is kept in Git LFS and forge could not get it.
// It is reported in place of a diff or a merge: the pointer's text is never what
// anyone meant to compare.
type LFSUnavailableError struct {
	What    string // the file and where it was read from, e.g. "model.glb at HEAD~1"
	Pointer LFSPointer
	Reason  string // why the file is not here
	Fix     string // what to do about it
}

func (e *LFSUnavailableError) Error() string {
	return fmt.Sprintf("%s is stored in Git LFS (%s), and %s\n  %s", e.What, FormatSize(e.Pointer.Size), e.Reason, e.Fix)
}

// ResolveLFS returns data unchanged unless it is a Git LFS pointer, in which case
// it returns the file the pointer stands for. what names the file and where it
// was read from, for the error.
//
// git-lfs does the work, through `git lfs smudge`, the same command git runs to
// check an LFS file out. The file comes from git-lfs's local store when it is
// there, and otherwise git-lfs downloads that one object and keeps it in the
// store, so the next read is local. Sign-in, the server's address and every
// setting that skips downloads (GIT_LFS_SKIP_SMUDGE, lfs.fetchinclude,
// lfs.fetchexclude) are git-lfs's, as they are for a checkout.
//
// When the file cannot be had — git-lfs is not installed, the download fails, or
// it is being skipped — the error is an *LFSUnavailableError naming the size and
// the fix.
func ResolveLFS(ctx context.Context, repoDir, path, what string, data []byte) ([]byte, error) {
	ptr, ok := ParseLFSPointer(data)
	if !ok {
		return data, nil
	}
	var out bytes.Buffer
	if err := smudge(ctx, repoDir, path, what, ptr, data, &out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// smudge writes the file ptr stands for to w, through `git lfs smudge`: the
// work ResolveLFS describes, for a caller that wants the file somewhere other
// than in memory. pointer is the pointer's own text, which git-lfs reads.
func smudge(ctx context.Context, repoDir, path, what string, ptr LFSPointer, pointer []byte, w io.Writer) error {
	unavailable := func(reason, fix string) error {
		return &LFSUnavailableError{What: what, Pointer: ptr, Reason: reason, Fix: fix}
	}

	c := exec.CommandContext(ctx, "git", "lfs", "smudge", "--", path)
	c.Dir = repoDir
	c.Stdin = bytes.NewReader(pointer)
	out := &headWriter{w: w}
	c.Stdout = out
	stderr, err := c.StderrPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return fmt.Errorf("running git lfs smudge: %w", err)
	}
	var msg []string
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Downloading ") {
			// git-lfs's own "Downloading <file> (<size>)", so a long wait on a
			// download does not look like a hang.
			fmt.Fprintln(os.Stderr, line)
		}
		msg = append(msg, line)
	}
	_, _ = io.Copy(io.Discard, stderr) // a line too long to scan: drain the rest, so git-lfs is not left blocked writing it
	err = c.Wait()

	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if out.err != nil {
			return fmt.Errorf("writing %s: %w", what, out.err)
		}
		all := strings.Join(msg, "\n")
		if strings.Contains(all, "'lfs' is not a git command") {
			return unavailable("git-lfs is not installed, so only its pointer is here",
				"install git-lfs (https://git-lfs.com) and run `git lfs install`, then try again")
		}
		return unavailable("git-lfs could not download it: "+lfsErrorLine(msg),
			"check that the remote is reachable and that you are signed in to it, then try again")
	}
	// git-lfs hands the pointer back unchanged when it was told not to download.
	if out.n <= lfsPointerMax {
		if again, still := ParseLFSPointer(out.head); still && again.OID == ptr.OID {
			if LFSSkipSmudge() {
				return unavailable("GIT_LFS_SKIP_SMUDGE is set, so git-lfs did not download it",
					"run the command again with GIT_LFS_SKIP_SMUDGE unset")
			}
			return unavailable("git-lfs did not download it: lfs.fetchinclude or lfs.fetchexclude leaves it out",
				"change that setting to take it in, then try again")
		}
	}
	return nil
}

// headWriter passes everything on to w, counting it and keeping the first
// lfsPointerMax+1 bytes: enough to tell a pointer git-lfs handed back from the
// file, without holding the file.
type headWriter struct {
	w    io.Writer
	n    int64
	head []byte
	err  error // the first error w returned
}

func (h *headWriter) Write(p []byte) (int, error) {
	if room := lfsPointerMax + 1 - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
	}
	n, err := h.w.Write(p)
	h.n += int64(n)
	if err != nil && h.err == nil {
		h.err = err
	}
	return n, err
}

// lfsErrorLine picks the line of git-lfs's output that says what went wrong.
func lfsErrorLine(lines []string) string {
	for _, l := range lines {
		if strings.HasPrefix(l, "Error") {
			return strings.TrimSpace(l)
		}
	}
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "Downloading ") {
			return l
		}
	}
	return "no reason given"
}

// LFSSkipSmudge reports whether GIT_LFS_SKIP_SMUDGE asks git-lfs to leave
// pointers alone. git-lfs reads it as a boolean, so "0" and "false" do not skip.
func LFSSkipSmudge() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GIT_LFS_SKIP_SMUDGE"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// CleanLFS turns a file's content into the pointer git stores for it, keeping the
// content in git-lfs's local store, as `git add` does for a file Git LFS tracks.
// A merge driver needs it: git stores what a driver writes as the merged blob,
// with no filter in between.
func CleanLFS(ctx context.Context, repoDir, path string, content []byte) ([]byte, error) {
	c := exec.CommandContext(ctx, "git", "lfs", "clean", "--", path)
	c.Dir = repoDir
	c.Stdin = bytes.NewReader(content)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("git lfs clean %s: %s", path, msg)
		}
		return nil, fmt.Errorf("git lfs clean %s: %w", path, err)
	}
	if _, ok := ParseLFSPointer(out); !ok {
		return nil, fmt.Errorf("git lfs clean %s did not return a pointer", path)
	}
	return out, nil
}

// LFSInstalled reports whether git can run git-lfs.
func LFSInstalled(ctx context.Context) bool {
	return exec.CommandContext(ctx, "git", "lfs", "version").Run() == nil
}

// LFSFile is one file a commit keeps in Git LFS.
type LFSFile struct {
	Path    string
	Pointer LFSPointer
}

// LFSFilesAt lists the files a commit keeps in Git LFS, by reading every blob
// small enough to be a pointer. It needs git, and not git-lfs, so it can say what
// is missing on a machine where git-lfs is not installed.
func LFSFilesAt(ctx context.Context, repoDir, rev string) ([]LFSFile, error) {
	out, err := GitOutput(ctx, repoDir, "ls-tree", "-r", "-z", "--long", rev)
	if err != nil {
		return nil, err
	}
	var paths, objects []string
	for _, record := range strings.Split(string(out), "\x00") {
		// <mode> SP <type> SP <object> SP+ <size> TAB <path>
		meta, path, ok := strings.Cut(record, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 4 || fields[1] != "blob" || fields[0] == "120000" {
			continue
		}
		if size, err := strconv.Atoi(fields[3]); err != nil || size > lfsPointerMax {
			continue
		}
		paths = append(paths, path)
		objects = append(objects, fields[2])
	}
	if len(objects) == 0 {
		return nil, nil
	}

	c := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	c.Dir = repoDir
	c.Stdin = strings.NewReader(strings.Join(objects, "\n") + "\n")
	batch, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w", err)
	}
	var files []LFSFile
	r := bufio.NewReader(bytes.NewReader(batch))
	for _, path := range paths {
		// <object> SP <type> SP <size> LF <content> LF
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("reading git cat-file output: %w", err)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return nil, fmt.Errorf("unexpected git cat-file output: %q", header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, fmt.Errorf("unexpected git cat-file output: %q", header)
		}
		content := make([]byte, size+1)
		if _, err := io.ReadFull(r, content); err != nil {
			return nil, fmt.Errorf("reading git cat-file output: %w", err)
		}
		if ptr, ok := ParseLFSPointer(content[:size]); ok {
			files = append(files, LFSFile{Path: path, Pointer: ptr})
		}
	}
	return files, nil
}

// LFSPointersLeft is the part of files the working tree still holds as pointers:
// the ones git-lfs did not replace with the real file.
func LFSPointersLeft(repoDir string, files []LFSFile) []LFSFile {
	var left []LFSFile
	for _, f := range files {
		full := filepath.Join(repoDir, filepath.FromSlash(f.Path))
		st, err := os.Lstat(full)
		if err != nil || !st.Mode().IsRegular() || st.Size() > lfsPointerMax {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		if ptr, ok := ParseLFSPointer(data); ok && ptr.OID == f.Pointer.OID {
			left = append(left, f)
		}
	}
	return left
}

// IsLFSUnavailable reports whether err says a Git LFS file could not be had.
func IsLFSUnavailable(err error) bool {
	var u *LFSUnavailableError
	return errors.As(err, &u)
}
