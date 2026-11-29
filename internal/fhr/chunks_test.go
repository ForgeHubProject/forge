package fhr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// release is a fake renderer release: the files it publishes, and every path
// asked of it.
type release struct {
	mu        sync.Mutex
	files     map[string]string
	requested []string
}

func (r *release) publish(files map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files, r.requested = files, nil
}

func (r *release) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requested)
}

func (r *release) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requested = append(r.requested, req.URL.Path)
	body, ok := r.files[req.URL.Path]
	r.mu.Unlock()
	if !ok {
		http.NotFound(w, req)
		return
	}
	fmt.Fprint(w, body)
}

func installedChunkNames(t *testing.T, handlerID string) []string {
	t.Helper()
	var names []string
	for name, path := range InstalledRendererChunks(handlerID) {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, name+"="+string(data))
	}
	slices.Sort(names)
	return names
}

// A renderer's lazy chunks install with it, under the names its bundle imports
// them by: the 3D chunk, and the decoders that chunk fetches for a file that
// needs one. A chunk a newer release no longer publishes is removed, not served
// beside a bundle it wasn't built with.
func TestDownloadRendererInstallsItsChunks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rel := &release{}
	srv := httptest.NewServer(rel)
	defer srv.Close()

	m := parseManifest(t, fmt.Sprintf(`
name = "probe"

[formats]
".glb" = { handler = "gltf-scene", build = "deadbee" }

[assets.renderers]
"gltf-scene" = %q
`, srv.URL+"/gltf-scene-latest/renderer-gltf-scene.js"))

	rel.publish(map[string]string{
		"/gltf-scene-latest/renderer-gltf-scene.js":      "bundle 1",
		"/gltf-scene-latest/renderer-gltf-scene-3d.js":   "3d 1",
		"/gltf-scene-latest/renderer-gltf-scene-ktx2.js": "ktx2 1",
	})
	if _, err := DownloadRenderer(m, "gltf-scene", srv.URL); err != nil {
		t.Fatal(err)
	}
	want := []string{"renderer-gltf-scene-3d.js=3d 1", "renderer-gltf-scene-ktx2.js=ktx2 1"}
	if got := installedChunkNames(t, "gltf-scene"); !slices.Equal(got, want) {
		t.Fatalf("first release: installed %q, want %q", got, want)
	}

	rel.publish(map[string]string{
		"/gltf-scene-latest/renderer-gltf-scene.js":       "bundle 2",
		"/gltf-scene-latest/renderer-gltf-scene-3d.js":    "3d 2",
		"/gltf-scene-latest/renderer-gltf-scene-draco.js": "draco 2",
	})
	if _, err := DownloadRenderer(m, "gltf-scene", srv.URL); err != nil {
		t.Fatal(err)
	}
	want = []string{"renderer-gltf-scene-3d.js=3d 2", "renderer-gltf-scene-draco.js=draco 2"}
	if got := installedChunkNames(t, "gltf-scene"); !slices.Equal(got, want) {
		t.Fatalf("second release: installed %q, want %q", got, want)
	}

	// A release without a 3D chunk has no decoders either: they're the 3D
	// chunk's siblings. Nothing is asked for them, and the old ones go.
	rel.publish(map[string]string{
		"/gltf-scene-latest/renderer-gltf-scene.js": "bundle 3",
	})
	if _, err := DownloadRenderer(m, "gltf-scene", srv.URL); err != nil {
		t.Fatal(err)
	}
	if got := installedChunkNames(t, "gltf-scene"); len(got) != 0 {
		t.Fatalf("third release: installed %q, want no chunks", got)
	}
	wantAsked := []string{
		"/gltf-scene-latest/renderer-gltf-scene.js",
		"/gltf-scene-latest/renderer-gltf-scene-3d.js",
	}
	if got := rel.asked(); !slices.Equal(got, wantAsked) {
		t.Fatalf("third release: asked for %q, want only %q", got, wantAsked)
	}

	dir, err := RenderersDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "gltf-scene.js")); err != nil {
		t.Fatalf("the bundle itself should still be installed: %v", err)
	}
}
