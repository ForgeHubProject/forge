package fhr

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/forgehubproject/forge/internal/handler"
)

// The test binary doubles as a handler binary: run with FORGE_FAKE_HANDLER
// set, it answers one protocol call and exits, so the files transport is
// exercised across a real process boundary. It speaks the protocol revision
// in FORGE_FAKE_PROTOCOL and appends each request it gets to FORGE_FAKE_LOG.
func TestMain(m *testing.M) {
	if os.Getenv("FORGE_FAKE_HANDLER") != "" {
		os.Exit(actAsHandler(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fakeRequest struct {
	Op     string   `json:"op"`
	Files  []string `json:"files"`
	Out    string   `json:"out"`
	Take   []string `json:"take"`
	Format string   `json:"format"`
	Blobs  []int    `json:"blobs"`
}

func actAsHandler(args []string) int {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	stdin, _ := readAll(os.Stdin)
	if log := os.Getenv("FORGE_FAKE_LOG"); log != "" {
		f, _ := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fmt.Fprintf(f, "%s %s\n", sub, strings.TrimSpace(string(stdin)))
		f.Close()
	}
	protocol := os.Getenv("FORGE_FAKE_PROTOCOL")
	switch sub {
	case "info":
		fmt.Printf(`{"id":"fake","formats":[".fake"],"protocol":%q,"capabilities":{"semanticCompare":true,"semanticMerge":true,"applyChoices":true,"import":true,"export":true},"preview":"model/gltf-binary"}`+"\n", protocol)
		return 0
	case "diff": // protocol 1.0: base64 inside JSON
		var in struct{ Base, Head string }
		_ = json.Unmarshal(stdin, &in)
		b, _ := base64.StdEncoding.DecodeString(in.Base)
		h, _ := base64.StdEncoding.DecodeString(in.Head)
		if string(h) == "oom" {
			killSelf()
		}
		out, _ := json.Marshal(fakeDiff(b, h))
		fmt.Println(string(out))
		return 0
	case "call":
		if protocol != "1.1" {
			fmt.Fprintln(os.Stderr, "unknown subcommand: call")
			return 1
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown subcommand: "+sub)
		return 1
	}

	var r fakeRequest
	if err := json.Unmarshal(stdin, &r); err != nil {
		return fakeAnswer(map[string]any{"error": "request: " + err.Error()}, 1)
	}
	blobs := make([][]byte, len(r.Files))
	for i, p := range r.Files {
		if p == "" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return fakeAnswer(map[string]any{"error": err.Error()}, 1)
		}
		blobs[i] = b
	}
	cat := func() []byte {
		var all []byte
		for _, b := range blobs {
			all = append(all, b...)
		}
		return all
	}
	var result any = map[string]any{}
	var out []byte
	switch r.Op {
	case "diff":
		switch string(blobs[len(blobs)-1]) {
		case "fail":
			return fakeAnswer(map[string]any{"error": "parsing head: fail"}, 1)
		case "crash":
			fmt.Fprintln(os.Stderr, "panic: the handler fell over")
			return 2
		case "oom": // what the kernel's OOM killer does to a handler
			killSelf()
		case "hang":
			time.Sleep(time.Minute)
		}
		result = fakeDiff(blobs[0], blobs[1])
	case "merge":
		out = cat()
		result = map[string]any{"conflicts": []map[string]any{{"path": "x", "ours": 1, "theirs": 2}}}
		if string(blobs[2]) == "liar" {
			_ = os.WriteFile(r.Out, out, 0o644)
			return fakeAnswer(map[string]any{"result": result, "blobs": []int{len(out) + 1}}, 0)
		}
	case "applyChoices":
		out = []byte(string(blobs[0]) + "+" + strings.Join(r.Take, ",") + "+" + string(blobs[1]))
	case "preview", "import":
		out = []byte(strings.ToUpper(string(blobs[0])))
		result = map[string]any{"mediaType": "model/gltf-binary"}
	case "export":
		out = []byte(string(blobs[0]) + r.Format)
	}
	if out != nil {
		if err := os.WriteFile(r.Out, out, 0o644); err != nil {
			return fakeAnswer(map[string]any{"error": err.Error()}, 1)
		}
		return fakeAnswer(map[string]any{"result": result, "blobs": []int{len(out)}}, 0)
	}
	return fakeAnswer(map[string]any{"result": result}, 0)
}

// killSelf dies of SIGKILL, as a handler the system killed for its memory does
// (on Windows the process is terminated, which no signal describes).
func killSelf() {
	p, _ := os.FindProcess(os.Getpid())
	_ = p.Kill()
	time.Sleep(time.Minute)
}

func fakeDiff(base, head []byte) handler.StructuredDiff {
	return handler.StructuredDiff{Version: "1.0", Format: "fake", Changes: []handler.DiffChange{
		{Path: "file", Kind: "modified", Before: string(base), After: string(head)},
	}}
}

func fakeAnswer(v any, code int) int {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
	return code
}

func readAll(f *os.File) ([]byte, error) {
	var out []byte
	r := bufio.NewReader(f)
	buf := make([]byte, 64<<10)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			return out, nil
		}
	}
}

// fakeBinary sets up the test binary as a handler speaking protocol, with its
// requests logged, and forge's cache in a directory of the test's own.
func fakeBinary(t *testing.T, protocol string) (h *SubprocessHandler, log, cache string) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "requests.log")
	cache = filepath.Join(dir, "cache")
	t.Setenv("FORGE_FAKE_HANDLER", "1")
	t.Setenv("FORGE_FAKE_PROTOCOL", protocol)
	t.Setenv("FORGE_FAKE_LOG", log)
	t.Setenv("XDG_CACHE_HOME", cache) // os.UserCacheDir on Linux
	t.Setenv("HOME", dir)             // and on macOS
	return NewSubprocessHandler(context.Background(), bin, InstalledMeta{ID: "fake", Formats: []string{".fake"}}), log, cache
}

// requests reads the log back: one subcommand and its request per call.
func requests(t *testing.T, log string) (subs []string, reqs []fakeRequest) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		sub, body, _ := strings.Cut(line, " ")
		subs = append(subs, sub)
		var r fakeRequest
		if sub == "call" {
			if err := json.Unmarshal([]byte(body), &r); err != nil {
				t.Fatalf("request %q: %v", body, err)
			}
		}
		reqs = append(reqs, r)
	}
	return subs, reqs
}

// callDirsLeft lists the call directories still under forge's cache.
func callDirsLeft(t *testing.T, cache string) []string {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(cache, "forge", "tmp", "call-*"))
	return left
}

func TestADiffWithAProtocol11HandlerNamesFilesInForgesCache(t *testing.T) {
	h, log, cache := fakeBinary(t, "1.1")
	d, err := h.Diff([]byte("old model"), []byte("new model"))
	if err != nil {
		t.Fatal(err)
	}
	if c := d.Changes; len(c) != 1 || c[0].Before != "old model" || c[0].After != "new model" {
		t.Fatalf("diff = %+v", d)
	}
	subs, reqs := requests(t, log)
	if strings.Join(subs, " ") != "info call" {
		t.Fatalf("subcommands = %v, want info then call", subs)
	}
	r := reqs[1]
	root := filepath.Join(cache, "forge", "tmp") + string(filepath.Separator)
	if r.Op != "diff" || len(r.Files) != 2 || r.Out != "" || r.Blobs != nil {
		t.Fatalf("request = %+v", r)
	}
	for _, f := range r.Files {
		if !strings.HasPrefix(f, root) {
			t.Errorf("file %s is not under forge's cache %s", f, root)
		}
	}
	if left := callDirsLeft(t, cache); len(left) != 0 {
		t.Fatalf("the call left %v behind", left)
	}
}

func TestInfoIsAskedOnceForEveryCall(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.1")
	for i := 0; i < 3; i++ {
		if _, err := h.Diff([]byte("a"), []byte("b")); err != nil {
			t.Fatal(err)
		}
	}
	if subs, _ := requests(t, log); strings.Join(subs, " ") != "info call call call" {
		t.Fatalf("subcommands = %v", subs)
	}
}

func TestAnEmptySideIsTheEmptyPath(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.1")
	d, err := h.Diff(nil, []byte("added"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Changes[0].Before != "" || d.Changes[0].After != "added" {
		t.Fatalf("diff = %+v", d)
	}
	_, reqs := requests(t, log)
	if f := reqs[1].Files; len(f) != 2 || f[0] != "" || f[1] == "" {
		t.Fatalf("files = %q, want the base empty", f)
	}
}

func TestAProtocol10HandlerStillGetsBase64(t *testing.T) {
	h, log, _ := fakeBinary(t, "1.0")
	d, err := h.Diff([]byte("old"), []byte("new"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Changes[0].Before != "old" || d.Changes[0].After != "new" {
		t.Fatalf("diff = %+v", d)
	}
	if subs, _ := requests(t, log); strings.Join(subs, " ") != "info diff" {
		t.Fatalf("subcommands = %v, want info then the 1.0 diff", subs)
	}
}

func TestEveryCallWithABlobAnswerReadsItFromOut(t *testing.T) {
	h, log, cache := fakeBinary(t, "1.1")
	merged, ci, err := h.Merge([]byte("B"), []byte("O"), []byte("T"))
	if err != nil || string(merged) != "BOT" || ci == nil || ci.Conflicts[0].Path != "x" {
		t.Fatalf("merge = %q, %+v, %v", merged, ci, err)
	}
	applier, ok := h.ChoiceApplier()
	if !ok {
		t.Fatal("no applier")
	}
	resolved, err := applier.ApplyChoices([]byte("M"), []byte("T"), []string{"nodes/A", "nodes/B"})
	if err != nil || string(resolved) != "M+nodes/A,nodes/B+T" {
		t.Fatalf("applyChoices = %q, %v", resolved, err)
	}
	p, _ := h.Previewer()
	if b, err := p.Preview([]byte("obj")); err != nil || string(b) != "OBJ" {
		t.Fatalf("preview = %q, %v", b, err)
	}
	im, _ := h.Importer()
	if b, err := im.Import([]byte("obj")); err != nil || string(b) != "OBJ" {
		t.Fatalf("import = %q, %v", b, err)
	}
	ex, _ := h.Exporter()
	if b, err := ex.Export([]byte("glb"), ".obj"); err != nil || string(b) != "glb.obj" {
		t.Fatalf("export = %q, %v", b, err)
	}
	subs, reqs := requests(t, log)
	var ops []string
	for i, s := range subs {
		if s != "call" {
			continue
		}
		ops = append(ops, reqs[i].Op)
		if reqs[i].Out == "" {
			t.Errorf("%s was given no out", reqs[i].Op)
		}
	}
	if strings.Join(ops, " ") != "merge applyChoices preview import export" {
		t.Fatalf("ops = %v", ops)
	}
	if left := callDirsLeft(t, cache); len(left) != 0 {
		t.Fatalf("calls left %v behind", left)
	}
}

func TestACallsErrorIsTheHandlersOwnWords(t *testing.T) {
	h, _, cache := fakeBinary(t, "1.1")
	_, err := h.Diff([]byte("a"), []byte("fail"))
	if err == nil || !strings.HasSuffix(err.Error(), " diff: parsing head: fail") {
		t.Fatalf("err = %v", err)
	}
	if left := callDirsLeft(t, cache); len(left) != 0 {
		t.Fatalf("a failed call left %v behind", left)
	}
}

func TestACrashedCallSaysWhatItPrinted(t *testing.T) {
	h, _, _ := fakeBinary(t, "1.1")
	_, err := h.Diff([]byte("a"), []byte("crash"))
	if err == nil || !strings.Contains(err.Error(), "exit status 2") || !strings.Contains(err.Error(), "panic: the handler fell over") {
		t.Fatalf("err = %v", err)
	}
}

func TestAHandlerTheSystemKilledIsSaidToHaveRunOutOfMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no process dies of a signal on Windows")
	}
	for _, protocol := range []string{"1.1", "1.0"} {
		h, _, _ := fakeBinary(t, protocol)
		_, err := h.Diff([]byte("a"), []byte("oom"))
		want := "diff was killed by the system, most likely for running out of memory"
		if protocol == "1.1" { // the files transport knows what it handed over
			want += " on files of 1 B and 3 B"
		}
		var exit *exec.ExitError
		if err == nil || !strings.Contains(err.Error(), want+": signal: killed") || !errors.As(err, &exit) {
			t.Errorf("protocol %s: err = %v, want it to say %q and wrap the exit", protocol, err, want)
		}
	}
}

func TestAHandlerForgeStoppedIsNotSaidToHaveRunOutOfMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no process dies of a signal on Windows")
	}
	fakeBinary(t, "1.1")
	bin, _ := os.Executable()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	h := NewSubprocessHandler(ctx, bin, InstalledMeta{ID: "fake", Formats: []string{".fake"}})
	_, err := h.Diff([]byte("a"), []byte("hang"))
	if err == nil || strings.Contains(err.Error(), "memory") || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("err = %v, want forge's own kill reported as the deadline it was", err)
	}
}

func TestSizesReadAsPeopleReadThem(t *testing.T) {
	for n, want := range map[int64]string{13: "13 B", 999: "999 B", 4_200_000: "4.2 MB", 2_992_475_269: "3.0 GB"} {
		if got := formatSize(n); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestAnAnswerWhoseLengthIsWrongIsRefused(t *testing.T) {
	h, _, _ := fakeBinary(t, "1.1")
	_, _, err := h.Merge([]byte("B"), []byte("O"), []byte("liar"))
	if err == nil || !strings.Contains(err.Error(), "says it wrote [7] bytes, and the file holds 6") {
		t.Fatalf("err = %v", err)
	}
}

func TestACallSweepsUpDirectoriesAKilledForgeLeft(t *testing.T) {
	h, _, cache := fakeBinary(t, "1.1")
	root := filepath.Join(cache, "forge", "tmp")
	stale, fresh := filepath.Join(root, "call-stale"), filepath.Join(root, "call-fresh")
	for _, d := range []string{stale, fresh} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * callStaleAfter)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Diff([]byte("a"), []byte("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a day-old call directory is still there: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a call directory another forge may be using went: %v", err)
	}
}

func TestProtocolAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"1.1": true, "1.2": true, "2.0": true, "1.10": true, " 1.1 ": true,
		"1.0": false, "1": false, "": false, "1.x": false, "v1.1": false, "0.9": false, "-1.5": false,
	} {
		if got := protocolAtLeast(v, 1, 1); got != want {
			t.Errorf("protocolAtLeast(%q) = %v, want %v", v, got, want)
		}
	}
}
