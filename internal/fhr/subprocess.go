package fhr

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/forgehubproject/forge/internal/handler"
)

// SubprocessHandler wraps an FHR handler binary as a ForgeHandler.
// Match is fast (extension check from metadata); Diff/Merge spawn the subprocess.
//
// Those are the calls it always makes. A call the protocol makes optional —
// `apply-choices` — is made only when the binary declares it in `info`: a
// method that spawned a subcommand the handler never promised would be forge
// inventing a call on every handler author's behalf, answered everywhere with
// "unknown subcommand". So SubprocessHandler does not implement
// handler.ConflictApplier itself; ChoiceApplier asks the binary first.
//
// ctx is held rather than taken per call because ForgeHandler's methods take
// none: it bounds the subprocesses this handler spawns, so a caller that builds
// one registry per cancellable unit of work — a request rather than a process —
// gets a handler that dies with that work instead of outliving it.
type SubprocessHandler struct {
	binaryPath string
	id         string
	formats    []string
	ctx        context.Context

	// The binary's own info, asked at most once and only when an optional call
	// needs it: nil when it answered none.
	infoOnce sync.Once
	info     *Info
}

// NewSubprocessHandler builds a SubprocessHandler from a binary path and
// pre-loaded metadata (avoids an info subprocess call on every registry build).
func NewSubprocessHandler(ctx context.Context, binaryPath string, meta InstalledMeta) *SubprocessHandler {
	if ctx == nil {
		ctx = context.Background()
	}
	return &SubprocessHandler{
		binaryPath: binaryPath,
		id:         meta.ID,
		formats:    meta.Formats,
		ctx:        ctx,
	}
}

// Format implements handler.Namer.
func (h *SubprocessHandler) Format() string { return h.id }

// Match implements handler.ForgeHandler.
// Uses the cached formats list — no subprocess spawned on status/diff discovery.
func (h *SubprocessHandler) Match(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	for _, f := range h.formats {
		if f == ext {
			return true
		}
	}
	return false
}

// Diff implements handler.ForgeHandler.
func (h *SubprocessHandler) Diff(base, head handler.Blob) (handler.StructuredDiff, error) {
	if h.speaksCall() {
		var diff handler.StructuredDiff
		_, err := h.call("diff", nil, &diff, false, base, head)
		return diff, err
	}
	inp, _ := json.Marshal(struct {
		Base string `json:"base"`
		Head string `json:"head"`
	}{
		Base: base64.StdEncoding.EncodeToString(base),
		Head: base64.StdEncoding.EncodeToString(head),
	})
	out, err := runSubprocess(h.ctx, h.binaryPath, "diff", inp)
	if err != nil {
		return handler.StructuredDiff{}, err
	}
	var diff handler.StructuredDiff
	if err := json.Unmarshal(out, &diff); err != nil {
		return handler.StructuredDiff{}, fmt.Errorf("parsing diff output from %s: %w", h.id, err)
	}
	return diff, nil
}

// TakesFiles implements handler.FileDiffer: the binary speaks protocol 1.1's
// `call`, so it can be handed files by path.
func (h *SubprocessHandler) TakesFiles() bool { return h.speaksCall() }

// DiffFiles implements handler.FileDiffer. A binary that can't take files is
// given their bytes instead, read here, so the call is safe on any handler.
func (h *SubprocessHandler) DiffFiles(base, head string) (handler.StructuredDiff, error) {
	if !h.speaksCall() {
		b, err := readSide(base)
		if err != nil {
			return handler.StructuredDiff{}, err
		}
		hd, err := readSide(head)
		if err != nil {
			return handler.StructuredDiff{}, err
		}
		return h.Diff(b, hd)
	}
	var diff handler.StructuredDiff
	err := h.callFiles("diff", nil, &diff, []string{base, head}, "")
	return diff, err
}

// readSide reads one side's file, "" being a side with none.
func readSide(path string) (handler.Blob, error) {
	if path == "" {
		return nil, nil
	}
	return os.ReadFile(path)
}

// Merge implements handler.ForgeHandler.
func (h *SubprocessHandler) Merge(base, ours, theirs handler.Blob) (handler.Blob, *handler.ConflictInfo, error) {
	if h.speaksCall() {
		var result struct {
			Conflicts []handler.SemanticConflict `json:"conflicts,omitempty"`
		}
		merged, err := h.call("merge", nil, &result, true, base, ours, theirs)
		if err != nil {
			return nil, nil, err
		}
		var ci *handler.ConflictInfo
		if len(result.Conflicts) > 0 {
			ci = &handler.ConflictInfo{Conflicts: result.Conflicts}
		}
		return merged, ci, nil
	}
	inp, _ := json.Marshal(struct {
		Base   string `json:"base"`
		Ours   string `json:"ours"`
		Theirs string `json:"theirs"`
	}{
		Base:   base64.StdEncoding.EncodeToString(base),
		Ours:   base64.StdEncoding.EncodeToString(ours),
		Theirs: base64.StdEncoding.EncodeToString(theirs),
	})
	out, err := runSubprocess(h.ctx, h.binaryPath, "merge", inp)
	if err != nil {
		return nil, nil, err
	}
	var result struct {
		Blob      string                     `json:"blob"`
		Conflicts []handler.SemanticConflict `json:"conflicts,omitempty"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, nil, fmt.Errorf("parsing merge output from %s: %w", h.id, err)
	}
	merged, err := base64.StdEncoding.DecodeString(result.Blob)
	if err != nil {
		return nil, nil, fmt.Errorf("decoding merged blob from %s: %w", h.id, err)
	}
	var ci *handler.ConflictInfo
	if len(result.Conflicts) > 0 {
		ci = &handler.ConflictInfo{Conflicts: result.Conflicts}
	}
	return merged, ci, nil
}

// declared is the binary's info, asked once; nil when it answers none.
func (h *SubprocessHandler) declared() *Info {
	h.infoOnce.Do(func() {
		if info, err := HandlerInfo(h.ctx, h.binaryPath); err == nil {
			h.info = info
		}
	})
	return h.info
}

// ChoiceApplier implements handler.ChoiceApplierProvider: a ConflictApplier
// when the binary declares `capabilities.applyChoices` in its info. A binary
// that answers nothing, or declares nothing, cannot apply choices — which is
// the honest answer for every handler that predates the call.
func (h *SubprocessHandler) ChoiceApplier() (handler.ConflictApplier, bool) {
	info := h.declared()
	if info == nil || info.Capabilities == nil || info.Capabilities.ApplyChoices == nil || !*info.Capabilities.ApplyChoices {
		return nil, false
	}
	return subprocessApplier{h}, true
}

// subprocessApplier makes the protocol's `apply-choices` call.
type subprocessApplier struct{ h *SubprocessHandler }

func (a subprocessApplier) ApplyChoices(merged, theirs handler.Blob, takePaths []string) (handler.Blob, error) {
	if takePaths == nil {
		takePaths = []string{}
	}
	if a.h.speaksCall() {
		return a.h.call("applyChoices", map[string]any{"take": takePaths}, nil, true, merged, theirs)
	}
	inp, _ := json.Marshal(struct {
		Merged string   `json:"merged"`
		Theirs string   `json:"theirs"`
		Take   []string `json:"take"`
	}{
		Merged: base64.StdEncoding.EncodeToString(merged),
		Theirs: base64.StdEncoding.EncodeToString(theirs),
		Take:   takePaths,
	})
	out, err := runSubprocess(a.h.ctx, a.h.binaryPath, "apply-choices", inp)
	if err != nil {
		return nil, err
	}
	var result struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parsing apply-choices output from %s: %w", a.h.id, err)
	}
	blob, err := base64.StdEncoding.DecodeString(result.Blob)
	if err != nil {
		return nil, fmt.Errorf("decoding apply-choices blob from %s: %w", a.h.id, err)
	}
	return blob, nil
}

// Previewer implements handler.PreviewerProvider: a Previewer when the binary
// declares a `preview` media type in its info, and nothing otherwise — the
// call is never made on a binary that did not promise it.
func (h *SubprocessHandler) Previewer() (handler.Previewer, bool) {
	info := h.declared()
	if info == nil || info.Preview == "" {
		return nil, false
	}
	return subprocessPreviewer{h: h, mediaType: info.Preview}, true
}

func (c *InfoCapabilities) declares(p func(*InfoCapabilities) *bool) bool {
	if c == nil {
		return false
	}
	v := p(c)
	return v != nil && *v
}

// Importer implements handler.ImporterProvider: an Importer when the binary
// declares `capabilities.import`, and nothing otherwise — the call is never
// made on a binary that did not promise it.
func (h *SubprocessHandler) Importer() (handler.Importer, bool) {
	info := h.declared()
	if info == nil || !info.Capabilities.declares(func(c *InfoCapabilities) *bool { return c.Import }) {
		return nil, false
	}
	return subprocessImporter{h}, true
}

// Exporter implements handler.ExporterProvider, on `capabilities.export`.
func (h *SubprocessHandler) Exporter() (handler.Exporter, bool) {
	info := h.declared()
	if info == nil || !info.Capabilities.declares(func(c *InfoCapabilities) *bool { return c.Export }) {
		return nil, false
	}
	return subprocessExporter{h}, true
}

// subprocessImporter makes the protocol's `import` call.
type subprocessImporter struct{ h *SubprocessHandler }

func (i subprocessImporter) Import(blob handler.Blob) (handler.Blob, error) {
	if i.h.speaksCall() {
		return i.h.call("import", nil, nil, true, blob)
	}
	inp, _ := json.Marshal(struct {
		Blob string `json:"blob"`
	}{base64.StdEncoding.EncodeToString(blob)})
	return i.h.blobCall("import", inp)
}

// subprocessExporter makes the protocol's `export` call.
type subprocessExporter struct{ h *SubprocessHandler }

func (e subprocessExporter) Export(glb handler.Blob, format string) (handler.Blob, error) {
	if e.h.speaksCall() {
		return e.h.call("export", map[string]any{"format": format}, nil, true, glb)
	}
	inp, _ := json.Marshal(struct {
		Blob   string `json:"blob"`
		Format string `json:"format"`
	}{base64.StdEncoding.EncodeToString(glb), format})
	return e.h.blobCall("export", inp)
}

// blobCall runs a call whose answer is {"blob": "<base64>"}.
func (h *SubprocessHandler) blobCall(sub string, inp []byte) (handler.Blob, error) {
	out, err := runSubprocess(h.ctx, h.binaryPath, sub, inp)
	if err != nil {
		return nil, err
	}
	var result struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parsing %s output from %s: %w", sub, h.id, err)
	}
	b, err := base64.StdEncoding.DecodeString(result.Blob)
	if err != nil {
		return nil, fmt.Errorf("decoding %s blob from %s: %w", sub, h.id, err)
	}
	return b, nil
}

// subprocessPreviewer makes the protocol's `preview` call.
type subprocessPreviewer struct {
	h         *SubprocessHandler
	mediaType string
}

func (p subprocessPreviewer) PreviewMediaType() string { return p.mediaType }

// PreviewFile implements handler.FilePreviewer: the preview of the file at in,
// written to out. A binary that can't take files is given the bytes instead.
func (p subprocessPreviewer) PreviewFile(in, out string) error {
	if p.h.speaksCall() {
		return p.h.callFiles("preview", nil, nil, []string{in}, out)
	}
	blob, err := readSide(in)
	if err != nil {
		return err
	}
	preview, err := p.Preview(blob)
	if err != nil {
		return err
	}
	return os.WriteFile(out, preview, 0o600)
}

func (p subprocessPreviewer) Preview(blob handler.Blob) (handler.Blob, error) {
	if p.h.speaksCall() {
		return p.h.call("preview", nil, nil, true, blob)
	}
	inp, _ := json.Marshal(struct {
		Blob string `json:"blob"`
	}{base64.StdEncoding.EncodeToString(blob)})
	out, err := runSubprocess(p.h.ctx, p.h.binaryPath, "preview", inp)
	if err != nil {
		return nil, err
	}
	var result struct {
		Blob string `json:"blob"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return nil, fmt.Errorf("parsing preview output from %s: %w", p.h.id, err)
	}
	b, err := base64.StdEncoding.DecodeString(result.Blob)
	if err != nil {
		return nil, fmt.Errorf("decoding preview from %s: %w", p.h.id, err)
	}
	return b, nil
}

// Info is what a handler binary answers for the protocol's "info" call: the id
// it goes by, its own version, the extensions it claims, and the protocol
// revision it speaks. Capabilities is the handler's own declaration — a handler
// that omits it has said nothing about what it supports, which is not the same
// as saying it supports nothing.
type Info struct {
	ID           string            `json:"id"`
	Version      string            `json:"version"`
	Protocol     string            `json:"protocol"`
	Formats      []string          `json:"formats"`
	Capabilities *InfoCapabilities `json:"capabilities,omitempty"`
	// Preview is the media type of the optional `preview` call (FHR SPEC §7),
	// present only for handlers that have one.
	Preview string `json:"preview,omitempty"`
}

// InfoCapabilities is the optional capability block of an info answer. Both
// fields are pointers so an undeclared capability stays distinguishable from
// one declared false.
type InfoCapabilities struct {
	SemanticCompare *bool `json:"semanticCompare,omitempty"`
	SemanticMerge   *bool `json:"semanticMerge,omitempty"`
	// ApplyChoices says the binary answers `apply-choices` (FHR SPEC §7).
	ApplyChoices *bool `json:"applyChoices,omitempty"`
	// Import and Export say the binary answers `import` / `export` (FHR SPEC
	// §7): the 3D family's transcoding through glTF.
	Import *bool `json:"import,omitempty"`
	Export *bool `json:"export,omitempty"`
}

// HandlerInfo asks an installed handler binary to describe itself. The call is
// optional in the protocol, so a handler that does not implement it fails here
// and the caller reports the absence rather than inventing an answer.
func HandlerInfo(ctx context.Context, binaryPath string) (*Info, error) {
	out, err := runSubprocess(ctx, binaryPath, "info", nil)
	if err != nil {
		return nil, err
	}
	var info Info
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("parsing info output from %s: %w", filepath.Base(binaryPath), err)
	}
	return &info, nil
}

// subprocessWaitDelay bounds how long a killed handler's pipes are waited on
// once its context is done.
const subprocessWaitDelay = 2 * time.Second

// runSubprocess runs one handler call to completion. The context is the caller's
// bound on it: a handler that never returns is killed with the work that asked
// for it rather than left behind, which is the difference between a command and
// a server that keeps answering.
func runSubprocess(ctx context.Context, binary, subcommand string, stdin []byte) ([]byte, error) {
	stdout, stderr, err := runProcess(ctx, binary, subcommand, stdin)
	if err != nil {
		return nil, handlerFailed(ctx, binary, subcommand, err, stderr, nil)
	}
	return bytes.TrimSpace(stdout), nil
}

// handlerFailed says why a handler process did not finish. A handler killed
// with SIGKILL that forge did not stop itself was almost always killed by the
// system for running out of memory: the Linux OOM killer, or macOS under
// memory pressure. "signal: killed" alone does not say that, so the error does,
// with the sizes of the files the handler was working on (sizes, when known).
func handlerFailed(ctx context.Context, binary, op string, err error, stderr []byte, sizes []int64) error {
	name := filepath.Base(binary)
	stderr = bytes.TrimSpace(stderr)
	// When forge itself stopped the call (ctx.Err() set), surface that error
	// instead of the raw "signal: killed" from exec.CommandContext.
	if ctx != nil && ctx.Err() != nil {
		return fmt.Errorf("%s %s: %w (stderr: %s)", name, op, ctx.Err(), stderr)
	}
	if !killedBySystem(ctx, err) {
		return fmt.Errorf("%s %s: %w (stderr: %s)", name, op, err, stderr)
	}
	on := ""
	if len(sizes) > 0 {
		s := make([]string, len(sizes))
		for i, n := range sizes {
			s[i] = formatSize(n)
		}
		on = " on files of " + strings.Join(s, " and ")
	}
	if len(stderr) > 0 {
		return fmt.Errorf("%s %s was killed by the system, most likely for running out of memory%s: %w (stderr: %s)", name, op, on, err, stderr)
	}
	return fmt.Errorf("%s %s was killed by the system, most likely for running out of memory%s: %w", name, op, on, err)
}

// killedBySystem says whether err is a handler that died of SIGKILL while its
// call was still wanted. forge kills a handler with the same signal when the
// call's context ends (a deadline, Ctrl-C), and that is forge's doing, not a
// shortage of memory. On Windows no process dies of a signal, so this is false.
func killedBySystem(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	ws, ok := exit.Sys().(interface {
		Signaled() bool
		Signal() syscall.Signal
	})
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// formatSize writes a byte count the way forgerepo.FormatSize does (13 B,
// 4.2 MB, 3.0 GB); forgerepo imports this package, so it cannot be used here.
func formatSize(n int64) string {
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

// runProcess runs one handler call and hands back both streams, whatever its
// exit status: `call` answers on stdout even when it fails.
func runProcess(ctx context.Context, binary, subcommand string, stdin []byte) (stdout, stderr []byte, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, binary, subcommand)
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	// A killed handler that left a child of its own holding the pipes would
	// otherwise keep this wait — and a caller shutting down behind it — blocked
	// on output nobody is going to read.
	cmd.WaitDelay = subprocessWaitDelay
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

// ── the files transport (protocol 1.1) ─────────────────────────────────────────

// speaksCall says whether the binary answers `call` (FHR SPEC §7, protocol
// 1.1), which names files instead of sending them as base64. A binary that
// answers no info, or an older protocol, gets the 1.0 subcommands.
func (h *SubprocessHandler) speaksCall() bool {
	info := h.declared()
	return info != nil && protocolAtLeast(info.Protocol, 1, 1)
}

// protocolAtLeast compares a "major.minor" protocol revision. Anything that
// does not read as one is 1.0, which is what the spec says it is.
func protocolAtLeast(v string, major, minor int) bool {
	ma, mi, _ := strings.Cut(strings.TrimSpace(v), ".")
	gotMajor, err1 := strconv.Atoi(ma)
	gotMinor, err2 := strconv.Atoi(mi)
	if err1 != nil || err2 != nil || gotMajor < 0 || gotMinor < 0 {
		return false
	}
	return gotMajor > major || (gotMajor == major && gotMinor >= minor)
}

// call makes one `call` request with blobs forge holds in memory. Each goes
// to a file in a directory of its own, and comes out of the request as a
// path; an empty blob is the empty path the spec gives it. When the call
// answers with a blob (withOut), the handler writes it there too, and it is
// read back. The directory goes when the call is done.
func (h *SubprocessHandler) call(op string, params map[string]any, result any, withOut bool, blobs ...handler.Blob) (handler.Blob, error) {
	dir, err := callDir()
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	files := make([]string, len(blobs))
	for i, b := range blobs {
		if len(b) == 0 {
			continue
		}
		files[i] = filepath.Join(dir, strconv.Itoa(i))
		if err := os.WriteFile(files[i], b, 0o600); err != nil {
			return nil, fmt.Errorf("%s %s: %w", h.id, op, err)
		}
	}
	out := ""
	if withOut {
		out = filepath.Join(dir, "out")
	}
	if err := h.callFiles(op, params, result, files, out); err != nil {
		return nil, err
	}
	if !withOut {
		return nil, nil
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("reading %s's %s: %w", h.id, op, err)
	}
	return b, nil
}

// callFiles makes one `call` request for files already on disk, and decodes
// its result into result (when not nil). out, when given, is where the
// handler writes the blob its answer carries; it is checked to be there, at
// the length the answer gives.
func (h *SubprocessHandler) callFiles(op string, params map[string]any, result any, files []string, out string) error {
	req := map[string]any{"op": op, "files": files}
	for k, v := range params {
		req[k] = v
	}
	if out != "" {
		req["out"] = out
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	stdout, stderr, runErr := runProcess(h.ctx, h.binaryPath, "call", body)
	failed := func() error {
		var sizes []int64
		for _, f := range files {
			if st, err := os.Stat(f); f != "" && err == nil {
				sizes = append(sizes, st.Size())
			}
		}
		return handlerFailed(h.ctx, h.binaryPath, op, runErr, stderr, sizes)
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
		Blobs  []int           `json:"blobs"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &resp); err != nil {
		if runErr != nil {
			return failed()
		}
		return fmt.Errorf("parsing %s output from %s: %w", op, h.id, err)
	}
	if resp.Error != "" {
		return fmt.Errorf("%s %s: %s", filepath.Base(h.binaryPath), op, resp.Error)
	}
	if runErr != nil {
		return failed()
	}
	if result != nil {
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("parsing %s output from %s: %w", op, h.id, err)
		}
	}
	if out == "" {
		return nil
	}
	st, err := os.Stat(out)
	if err != nil {
		return fmt.Errorf("%s %s wrote no file: %w", h.id, op, err)
	}
	if len(resp.Blobs) != 1 || int64(resp.Blobs[0]) != st.Size() {
		return fmt.Errorf("%s %s says it wrote %v bytes, and the file holds %d", h.id, op, resp.Blobs, st.Size())
	}
	return nil
}

// callStaleAfter is how old a call's directory must be before another call
// takes it for one a killed forge left behind.
const callStaleAfter = 24 * time.Hour

// workPrefixes name the directories forge makes under CallTempRoot: one per
// call ("call-"), and one per comparison for the revisions it streams out of
// git ("files-", forgerepo).
var workPrefixes = []string{"call-", "files-"}

// callDir makes a directory for one call's files, under CallTempRoot.
func callDir() (string, error) { return WorkDir("call-") }

// WorkDir makes a directory of forge's own under CallTempRoot, its name
// prefix (one of workPrefixes) and a random suffix. First it removes any of
// forge's directories there that a killed forge left behind more than
// callStaleAfter ago; one younger may be another forge's, still in use.
func WorkDir(prefix string) (string, error) {
	root := CallTempRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("making %s: %w", root, err)
	}
	for _, p := range workPrefixes {
		old, _ := filepath.Glob(filepath.Join(root, p+"*"))
		for _, d := range old {
			if st, err := os.Stat(d); err == nil && time.Since(st.ModTime()) > callStaleAfter {
				_ = os.RemoveAll(d)
			}
		}
	}
	return os.MkdirTemp(root, prefix)
}

// CallTempRoot is where forge puts the files it hands a handler: forge's own
// directory in the user's cache, not the system's temporary directory, which
// is often kept in memory (tmpfs) and so would hold a large model in RAM after
// all.
func CallTempRoot() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "forge", "tmp")
	}
	return filepath.Join(os.TempDir(), "forge")
}
