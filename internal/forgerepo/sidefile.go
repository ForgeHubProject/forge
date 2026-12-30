package forgerepo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/forgehubproject/forge/internal/fhr"
)

// ── one side of a comparison, as a file ─────────────────────────────────────────────────────────────
//
// A handler that takes files (FHR protocol 1.1) is handed each side by path,
// so forge never holds a model in memory. Where the bytes already sit in a
// file, that file is the side: the working tree's, or the copy git-lfs keeps
// in its local store for a file kept in Git LFS. Only a revision's blob, which
// lives compressed in git's object database, is streamed out to a file of
// forge's own, in a directory the comparison removes when it closes.

// sideScratch is the directory a comparison writes the files it makes into,
// made on first use.
type sideScratch struct{ dir string }

// file creates a new file in the scratch directory, named for the side.
func (s *sideScratch) file(name string) (*os.File, error) {
	if s.dir == "" {
		dir, err := fhr.WorkDir("files-")
		if err != nil {
			return nil, err
		}
		s.dir = dir
	}
	return os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

// remove takes the scratch directory away, and with it every file it made.
func (s *sideScratch) remove() error {
	if s.dir == "" {
		return nil
	}
	err := os.RemoveAll(s.dir)
	s.dir = ""
	return err
}

// sideFileAt returns a file holding path's bytes at one source, and whether the
// source holds a blob there at all: blobAt's answer, as a file instead of in
// memory. name names the side ("base" or "head") for the scratch file. A Git
// LFS pointer, on either side, is swapped for the file it stands for.
func sideFileAt(ctx context.Context, repoDir string, src Source, path, entry, name string, scratch *sideScratch) (string, bool, error) {
	if entry != "blob" {
		return "", false, nil
	}
	if src.Kind == SourceWorktree {
		full := filepath.Join(repoDir, filepath.FromSlash(path))
		st, err := os.Lstat(full)
		if err != nil {
			return "", false, fmt.Errorf("reading %s: %w", path, err)
		}
		// A symlink's content is the path it names (see blobAt): that text, not
		// the file it points to, is the side.
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(full)
			if err != nil {
				return "", false, fmt.Errorf("reading %s: %w", path, err)
			}
			p, err := writeScratch(scratch, name, []byte(target))
			return p, err == nil, err
		}
		// Only a file small enough to be a pointer is read: git-lfs may have left
		// one on disk, standing for the file HEAD holds.
		if st.Size() <= lfsPointerMax {
			data, err := os.ReadFile(full)
			if err != nil {
				return "", false, fmt.Errorf("reading %s: %w", path, err)
			}
			if ptr, ok := ParseLFSPointer(data); ok {
				p, err := lfsSideFile(ctx, repoDir, path, path+" in the working tree", ptr, data, name, scratch)
				return p, err == nil, err
			}
		}
		return full, true, nil
	}

	spec := src.Rev + ":" + path
	size, err := blobSize(ctx, repoDir, spec)
	if err != nil {
		return "", false, fmt.Errorf("reading %s at %s: %w", path, src.Name, err)
	}
	if size <= lfsPointerMax {
		data, err := GitOutput(ctx, repoDir, "cat-file", "blob", spec)
		if err != nil {
			return "", false, fmt.Errorf("reading %s at %s: %w", path, src.Name, err)
		}
		if ptr, ok := ParseLFSPointer(data); ok {
			p, err := lfsSideFile(ctx, repoDir, path, path+" at "+src.Name, ptr, data, name, scratch)
			return p, err == nil, err
		}
		p, err := writeScratch(scratch, name, data)
		return p, err == nil, err
	}
	p, err := streamBlob(ctx, repoDir, spec, name, scratch)
	if err != nil {
		return "", false, fmt.Errorf("reading %s at %s: %w", path, src.Name, err)
	}
	return p, true, nil
}

// blobSize asks git for the size of the blob spec names, without reading it.
func blobSize(ctx context.Context, repoDir, spec string) (int64, error) {
	out, err := GitOutput(ctx, repoDir, "cat-file", "-s", spec)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}

// streamBlob writes the blob spec names to a scratch file, straight from git:
// `git cat-file blob` streams a large blob rather than reading it whole.
func streamBlob(ctx context.Context, repoDir, spec, name string, scratch *sideScratch) (string, error) {
	f, err := scratch.file(name)
	if err != nil {
		return "", err
	}
	c := exec.CommandContext(ctx, "git", "cat-file", "blob", spec)
	c.Dir = repoDir
	c.Stdout = f
	var stderr strings.Builder
	c.Stderr = &stderr
	runErr := c.Run()
	closeErr := f.Close()
	if runErr != nil {
		return "", fmt.Errorf("%w: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	if closeErr != nil {
		return "", closeErr
	}
	return f.Name(), nil
}

// writeScratch writes a few bytes forge already holds to a scratch file.
func writeScratch(scratch *sideScratch, name string, data []byte) (string, error) {
	f, err := scratch.file(name)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return f.Name(), nil
}

// lfsSideFile returns a file holding the file ptr stands for. When git-lfs
// already keeps it in the repository's local store, at the size the pointer
// gives, that file is the side, as git-lfs itself would read it for a checkout.
// Otherwise git-lfs smudges the pointer, downloading the object if it must
// (ResolveLFS), into a scratch file.
func lfsSideFile(ctx context.Context, repoDir, path, what string, ptr LFSPointer, pointer []byte, name string, scratch *sideScratch) (string, error) {
	if stored := lfsStoredObject(ctx, repoDir, ptr); stored != "" {
		return stored, nil
	}
	f, err := scratch.file(name)
	if err != nil {
		return "", err
	}
	err = smudge(ctx, repoDir, path, what, ptr, pointer, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return f.Name(), nil
}

// lfsStoredObject is the path of ptr's object in the repository's local Git LFS
// store, or "" when it isn't there at its full size. The store is git-lfs's:
// lfs.storage when set (relative to the git directory), else the lfs directory
// in the repository's common git directory, which linked worktrees share.
func lfsStoredObject(ctx context.Context, repoDir string, ptr LFSPointer) string {
	out, err := GitOutput(ctx, repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return ""
	}
	gitDir := strings.TrimSpace(string(out))
	storage := filepath.Join(gitDir, "lfs")
	if v, err := GitOutput(ctx, repoDir, "config", "--get", "lfs.storage"); err == nil {
		if s := strings.TrimSpace(string(v)); s != "" {
			if !filepath.IsAbs(s) {
				s = filepath.Join(gitDir, s)
			}
			storage = s
		}
	}
	p := filepath.Join(storage, "objects", ptr.OID[0:2], ptr.OID[2:4], ptr.OID)
	if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() == ptr.Size {
		return p
	}
	return ""
}

// SideSize is the size of a side's file, 0 for a side with none.
func SideSize(path string) int64 {
	if path == "" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}
