package webdiff

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestPayload(t *testing.T) Payload {
	t.Helper()
	dir := t.TempDir()
	rendererPath := filepath.Join(dir, "gltf-scene.js")
	if err := os.WriteFile(rendererPath, []byte("export default { mount(){} };\n"), 0644); err != nil {
		t.Fatal(err)
	}
	return Payload{
		FilePath:   "models/robot.glb",
		HandlerID:  "gltf-scene",
		Mode:       "diff",
		DiffJSON:   []byte(`{"version":"1.0","format":"gltf-scene","changes":[]}`),
		RendererJS: rendererPath,
		Base:       []byte("base-bytes"),
		Head:       []byte("head-bytes"),
	}
}

func doGet(t *testing.T, h http.Handler, path string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Result()
}

func TestRoutes(t *testing.T) {
	p := newTestPayload(t)
	h := withCSP("", p.handler())

	cases := []struct {
		path         string
		wantStatus   int
		wantCT       string
		wantContains string
	}{
		{"/", 200, "text/html", "models/robot.glb"},
		{"/app.js", 200, "text/javascript", `mode: "diff"`},
		{"/renderer.js", 200, "text/javascript", "export default"},
		{"/diff.json", 200, "application/json", `"format":"gltf-scene"`},
		{"/blob/base", 200, "application/octet-stream", "base-bytes"},
		{"/blob/head", 200, "application/octet-stream", "head-bytes"},
	}
	for _, c := range cases {
		resp := doGet(t, h, c.path)
		if resp.StatusCode != c.wantStatus {
			t.Errorf("%s: status = %d, want %d", c.path, resp.StatusCode, c.wantStatus)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, c.wantCT) {
			t.Errorf("%s: content-type = %q, want contains %q", c.path, ct, c.wantCT)
		}
		body, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(body), c.wantContains) {
			t.Errorf("%s: body missing %q; got %q", c.path, c.wantContains, string(body))
		}
	}
}

// The page can be pointed at any pair of revisions, so its header has to say
// which two versions it is showing — a reader who cannot tell whether they are
// looking at uncommitted work or at a historical commit cannot trust the view.
func TestIndexMetaNamesWhatIsCompared(t *testing.T) {
	p := newTestPayload(t)
	p.Compare = "HEAD~1 → the working tree"
	body, _ := io.ReadAll(doGet(t, withCSP("", p.handler()), "/").Body)
	if !strings.Contains(string(body), "comparing HEAD~1 → the working tree") {
		t.Errorf("header does not say what is compared; got:\n%s", string(body))
	}

	// With nothing to say, the header stays as it was.
	p.Compare = ""
	body, _ = io.ReadAll(doGet(t, withCSP("", p.handler()), "/").Body)
	got := string(body)
	if !strings.Contains(got, "handler: "+p.HandlerID+" · computed locally by forge") {
		t.Errorf("unexpected header without a comparison; got:\n%s", got)
	}
	if strings.Contains(got, "comparing") {
		t.Errorf("header invented a comparison; got:\n%s", got)
	}
}

func TestCSPHeaderPresent(t *testing.T) {
	p := newTestPayload(t)
	h := withCSP("", p.handler())
	resp := doGet(t, h, "/")
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("CSP not set as expected: %q", csp)
	}
	// GLB-embedded textures are materialized as blob:/data: URLs by the
	// renderer's loader; both are same-document byte sources, not egress.
	if !strings.Contains(csp, "img-src 'self' data: blob:") || !strings.Contains(csp, "connect-src 'self' data: blob:") {
		t.Fatalf("CSP must allow blob:/data: for embedded textures, got: %q", csp)
	}
	// The policy must never widen to real network egress.
	if strings.Contains(csp, "http:") || strings.Contains(csp, "https:") || strings.Contains(csp, "*") {
		t.Fatalf("CSP unexpectedly permits network sources: %q", csp)
	}
}

// gltf-scene's KTX2 and Draco decoders run in workers built from blob: URLs,
// compile WebAssembly there, and (Basis Universal's KTX2 transcoder) build
// functions with the Function constructor. Under `script-src 'self'` alone the
// browser refuses the worker, and the 3D view never finishes loading. Allowing
// them must not allow inline or blob: scripts on the page itself.
func TestCSPAllowsDecoderWorkers(t *testing.T) {
	p := newTestPayload(t)
	csp := doGet(t, withCSP("", p.handler()), "/").Header.Get("Content-Security-Policy")
	directives := map[string]string{}
	for _, d := range strings.Split(csp, ";") {
		name, value, _ := strings.Cut(strings.TrimSpace(d), " ")
		directives[name] = value
	}
	if got := directives["worker-src"]; got != "blob:" {
		t.Errorf("worker-src = %q, want %q", got, "blob:")
	}
	if got := directives["script-src"]; got != "'self' 'unsafe-eval'" {
		t.Errorf("script-src = %q, want %q", got, "'self' 'unsafe-eval'")
	}
}

// The page must tell the renderer how big each side actually is. A placeholder
// size is not a harmless stub: a renderer deciding whether it can afford to hold
// both versions in memory reads this number, and one that treats a non-positive
// size as "nothing here" silently drops a side forge is really serving.
func TestAppJSReportsRealBlobSizes(t *testing.T) {
	p := newTestPayload(t) // Base "base-bytes" (10), Head "head-bytes" (10)
	body, _ := io.ReadAll(doGet(t, withCSP("", p.handler()), "/app.js").Body)
	got := string(body)

	for _, want := range []string{
		`"base":{"url":"blob/base","size":10}`,
		`"head":{"url":"blob/head","size":10}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("app.js missing %s; got:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"size":0`) {
		t.Errorf("app.js still reports a placeholder size:\n%s", got)
	}
}

func TestAppJSSizesMatchServedBytes(t *testing.T) {
	p := newTestPayload(t)
	p.Base = make([]byte, 4096)
	p.Head = make([]byte, 1234)
	h := withCSP("", p.handler())

	body, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	if !strings.Contains(string(body), `"size":4096`) || !strings.Contains(string(body), `"size":1234`) {
		t.Fatalf("declared sizes do not match the payload; got:\n%s", string(body))
	}
	// The declared size must equal what the blob route actually serves, or the
	// renderer budgets against one number and receives another.
	for path, want := range map[string]int{"/blob/base": 4096, "/blob/head": 1234} {
		served, _ := io.ReadAll(doGet(t, h, path).Body)
		if len(served) != want {
			t.Errorf("%s served %d bytes, declared %d", path, len(served), want)
		}
	}
}

// A side with no bytes is a file this change added or deleted. Reporting it as a
// zero-length blob would be indistinguishable from a real but empty version, so
// it is reported as absent instead.
func TestAppJSReportsMissingSideAsNull(t *testing.T) {
	p := newTestPayload(t)
	p.Base = nil
	body, _ := io.ReadAll(doGet(t, withCSP("", p.handler()), "/app.js").Body)
	got := string(body)
	if !strings.Contains(got, `"base":null`) {
		t.Errorf("absent base should be null; got:\n%s", got)
	}
	if !strings.Contains(got, `"head":{"url":"blob/head"`) {
		t.Errorf("present head should still be described; got:\n%s", got)
	}
}

func TestUnknownPath404(t *testing.T) {
	p := newTestPayload(t)
	h := withCSP("", p.handler())
	if resp := doGet(t, h, "/secret"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp.StatusCode)
	}
}

func TestNilBlob404(t *testing.T) {
	p := newTestPayload(t)
	p.Base = nil
	h := withCSP("", p.handler())
	if resp := doGet(t, h, "/blob/base"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("nil blob status = %d, want 404", resp.StatusCode)
	}
}

// Each installed chunk is served where the bundle imports it from: beside
// /renderer.js, under its published name.
func TestServesChunksWhenPresent(t *testing.T) {
	p := newTestPayload(t) // HandlerID == "gltf-scene"
	dir := t.TempDir()
	p.Chunks = map[string]string{}
	for _, chunk := range []string{"3d", "ktx2", "draco"} {
		path := filepath.Join(dir, "gltf-scene-"+chunk+".js")
		if err := os.WriteFile(path, []byte("export default { chunk: \""+chunk+"\" };\n"), 0644); err != nil {
			t.Fatal(err)
		}
		p.Chunks["renderer-gltf-scene-"+chunk+".js"] = path
	}
	h := withCSP("", p.handler())

	for _, chunk := range []string{"3d", "ktx2", "draco"} {
		resp := doGet(t, h, "/renderer-gltf-scene-"+chunk+".js")
		if resp.StatusCode != 200 {
			t.Fatalf("%s chunk status = %d, want 200", chunk, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
			t.Errorf("%s chunk Content-Type = %q, want text/javascript (a module import needs it)", chunk, ct)
		}
		body, _ := io.ReadAll(resp.Body)
		if !strings.Contains(string(body), `chunk: "`+chunk+`"`) {
			t.Fatalf("%s chunk: wrong body served: %q", chunk, string(body))
		}
	}
}

func TestNoChunkRoutesWhenAbsent(t *testing.T) {
	p := newTestPayload(t) // no Chunks
	h := withCSP("", p.handler())
	for _, chunk := range []string{"3d", "ktx2", "draco"} {
		if resp := doGet(t, h, "/renderer-gltf-scene-"+chunk+".js"); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 with no %s chunk, got %d", chunk, resp.StatusCode)
		}
	}
}

func withPreviews(p Payload) Payload {
	p.FilePath = "models/desk.obj"
	p.HandlerID = "obj"
	p.PreviewType = "model/gltf-binary"
	p.PreviewBase = []byte("glTF-base")
	p.PreviewHead = []byte("glTF-head-longer")
	return p
}

// The handler's previews are served next to the blobs, typed as what the
// handler said they are, and the page's mount names their real sizes.
func TestServesPreviewsWhenPresent(t *testing.T) {
	p := withPreviews(newTestPayload(t))
	h := withCSP("", p.handler())
	for path, want := range map[string]string{"/preview/base": "glTF-base", "/preview/head": "glTF-head-longer"} {
		resp := doGet(t, h, path)
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != want {
			t.Errorf("%s: %d %q, want 200 %q", path, resp.StatusCode, body, want)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "model/gltf-binary" {
			t.Errorf("%s: Content-Type = %q", path, ct)
		}
	}
	body, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	want := `previews: {"base":{"url":"preview/base","size":9},"head":{"url":"preview/head","size":16}}`
	if !strings.Contains(string(body), want) {
		t.Errorf("app.js missing %s; got:\n%s", want, body)
	}
}

// A side whose preview failed (or does not exist) is null, like a missing blob.
func TestPreviewMissingSideIsNull(t *testing.T) {
	p := withPreviews(newTestPayload(t))
	p.PreviewBase = nil
	h := withCSP("", p.handler())
	body, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	if !strings.Contains(string(body), `previews: {"base":null,"head":{"url":"preview/head","size":16}}`) {
		t.Errorf("app.js should report the failed side as null; got:\n%s", body)
	}
	if resp := doGet(t, h, "/preview/base"); resp.StatusCode != 404 {
		t.Errorf("/preview/base: %d, want 404", resp.StatusCode)
	}
}

// Without previews the mount gets none — MountProps.previews is optional, and
// a renderer drawing from them falls back to its change tree — and there is no
// route to ask for one.
func TestNoPreviewsWhenAbsent(t *testing.T) {
	p := newTestPayload(t)
	h := withCSP("", p.handler())
	body, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	if !strings.Contains(string(body), "previews: undefined") {
		t.Errorf("app.js should pass no previews; got:\n%s", body)
	}
	if resp := doGet(t, h, "/preview/head"); resp.StatusCode != 404 {
		t.Errorf("/preview/head: %d, want 404", resp.StatusCode)
	}
	p.PreviewType = "model/gltf-binary" // declared, but both sides failed
	body, _ = io.ReadAll(doGet(t, withCSP("", p.handler()), "/app.js").Body)
	if !strings.Contains(string(body), "previews: undefined") {
		t.Errorf("app.js should pass no previews when none were made; got:\n%s", body)
	}
}

// fileT writes content to a file of the test's own and returns its path.
func fileT(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A side kept in a file is served from it, at the size it has on disk, and wins
// over any bytes: a large model is never held in memory to be served.
func TestServesSidesFromFiles(t *testing.T) {
	p := newTestPayload(t)
	p.Base, p.Head = nil, []byte("stale bytes")
	p.BaseFile = fileT(t, "base.glb", "base from disk")
	p.HeadFile = fileT(t, "head.glb", "head from a longer file")
	h := withCSP("", p.handler())
	for path, want := range map[string]string{"/blob/base": "base from disk", "/blob/head": "head from a longer file"} {
		resp := doGet(t, h, path)
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(body) != want {
			t.Errorf("%s: %d %q, want 200 %q", path, resp.StatusCode, body, want)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
			t.Errorf("%s: Content-Type = %q", path, ct)
		}
	}
	body, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	if want := `{"base":{"url":"blob/base","size":14},"head":{"url":"blob/head","size":23}}`; !strings.Contains(string(body), want) {
		t.Errorf("app.js missing %s; got:\n%s", want, body)
	}
}

// A file is served with ranges, so a renderer can read a large one in parts.
func TestServesAFileSideInRanges(t *testing.T) {
	p := newTestPayload(t)
	p.HeadFile = fileT(t, "head.glb", "0123456789")
	req := httptest.NewRequest(http.MethodGet, "/blob/head", nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	withCSP("", p.handler()).ServeHTTP(rec, req)
	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent || string(body) != "2345" || resp.Header.Get("Content-Range") != "bytes 2-5/10" {
		t.Fatalf("got %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
}

// A side whose file has gone says so instead of serving nothing as if it were empty.
func TestAFileSideThatHasGoneIsGone(t *testing.T) {
	p := newTestPayload(t)
	p.BaseFile = filepath.Join(t.TempDir(), "removed.glb")
	if resp := doGet(t, withCSP("", p.handler()), "/blob/base"); resp.StatusCode != http.StatusGone {
		t.Fatalf("status %d, want 410", resp.StatusCode)
	}
}

// Previews kept in files are served and sized from them, like the sides.
func TestServesPreviewsFromFiles(t *testing.T) {
	p := newTestPayload(t)
	p.PreviewType = "model/gltf-binary"
	p.PreviewHeadFile = fileT(t, "preview.glb", "glTF from disk")
	h := withCSP("", p.handler())
	resp := doGet(t, h, "/preview/head")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "glTF from disk" || resp.Header.Get("Content-Type") != "model/gltf-binary" {
		t.Fatalf("got %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}
	if resp := doGet(t, h, "/preview/base"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a missing preview: %d, want 404", resp.StatusCode)
	}
	js, _ := io.ReadAll(doGet(t, h, "/app.js").Body)
	if want := `previews: {"base":null,"head":{"url":"preview/head","size":14}}`; !strings.Contains(string(js), want) {
		t.Errorf("app.js missing %s; got:\n%s", want, js)
	}
}
