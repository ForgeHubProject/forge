// Package webdiff serves a locally-computed semantic diff to a loopback web
// page, rendered by an FHR renderer bundle. It is the local, zero-server
// equivalent of viewing a diff on ForgeHub: forge computes the StructuredDiff
// with the installed handler, then serves the renderer bundle + diff + blobs
// from 127.0.0.1 so nothing leaves the machine (SPEC-RENDERING.md §3b).
package webdiff

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
)

// Payload is everything the local page needs to render one file's diff.
type Payload struct {
	FilePath   string            // repo-relative path being diffed, for display
	HandlerID  string            // e.g. "gltf-scene", shown in the header
	Mode       string            // "diff" (default) or "merge"
	Compare    string            // which two versions these blobs are, for the header (may be "")
	DiffJSON   []byte            // marshaled StructuredDiff
	RendererJS string            // path to the installed renderer bundle
	Chunks     map[string]string // the renderer's lazy chunks: name the bundle imports → path (may be empty)
	Base       []byte            // the base side's blob (may be nil)
	Head       []byte            // the head side's blob (may be nil)

	// A side kept in a file instead, when the handler read files (forgerepo's
	// FileComparison): served straight from disk, so a large model is never
	// held in memory. A file, when set, wins over the bytes; "" is none.
	BaseFile, HeadFile string

	// The handler's previews of the same sides (FHR SPEC §7), for a format the
	// browser cannot draw from its own bytes — OBJ's GLB. Either may be nil;
	// PreviewType is their media type, "" when there are none.
	PreviewType              string
	PreviewBase, PreviewHead []byte
	// The previews as files, likewise.
	PreviewBaseFile, PreviewHeadFile string
}

// source is one byte source the page serves: a file on disk when path is
// set, else bytes held in memory, nil being none.
type source struct {
	bytes []byte
	path  string
}

func (p Payload) base() source        { return source{p.Base, p.BaseFile} }
func (p Payload) head() source        { return source{p.Head, p.HeadFile} }
func (p Payload) previewBase() source { return source{p.PreviewBase, p.PreviewBaseFile} }
func (p Payload) previewHead() source { return source{p.PreviewHead, p.PreviewHeadFile} }

func (s source) present() bool { return s.path != "" || s.bytes != nil }

// size is the source's length in bytes, 0 for none or a file gone missing.
func (s source) size() int64 {
	if s.path == "" {
		return int64(len(s.bytes))
	}
	st, err := os.Stat(s.path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// Serve starts the loopback server, prints the URL, tries to open a browser,
// and blocks serving requests until the process is interrupted.
func Serve(p Payload, openBrowser bool) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("starting local server: %w", err)
	}
	url := fmt.Sprintf("http://%s/", ln.Addr().String())

	srv := &http.Server{Handler: withCSP(p.handler())}

	subject := p.FilePath
	if p.Compare != "" {
		subject += " (" + p.Compare + ")"
	}
	fmt.Printf("forge diff for %s — computed locally, served at:\n\n    %s\n\n", subject, url)
	fmt.Println("Press Ctrl-C to stop.")
	if openBrowser {
		tryOpen(url)
	}
	return srv.Serve(ln)
}

func (p Payload) handler() http.Handler {
	mode := p.Mode
	if mode == "" {
		mode = "diff"
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, indexHTML, htmlEscape(p.FilePath), htmlEscape(p.metaLine()))
	})

	mux.HandleFunc("/app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		fmt.Fprintf(w, appJS, jsString(mode), p.blobsJSON(), p.previewsJS())
	})

	mux.HandleFunc("/renderer.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		http.ServeFile(w, r, p.RendererJS)
	})

	// The bundle lazy-imports its chunks as siblings: its 3D chunk
	// (/renderer-gltf-scene-3d.js), and the decoders that chunk fetches only for
	// a file that needs one (/renderer-gltf-scene-draco.js). Without a chunk the
	// bundle degrades gracefully: no "View in 3D", or that one file drawn as an
	// outline with a banner saying why.
	for name, path := range p.Chunks {
		mux.HandleFunc("/"+name, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			http.ServeFile(w, r, path)
		})
	}

	mux.HandleFunc("/diff.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(p.DiffJSON)
	})

	mux.HandleFunc("/blob/base", serveBlob(p.base()))
	mux.HandleFunc("/blob/head", serveBlob(p.head()))
	if p.PreviewType != "" {
		mux.HandleFunc("/preview/base", serveTyped(p.previewBase(), p.PreviewType))
		mux.HandleFunc("/preview/head", serveTyped(p.previewHead(), p.PreviewType))
	}

	return mux
}

func serveBlob(s source) http.HandlerFunc {
	return serveTyped(s, "application/octet-stream")
}

// serveTyped serves one source. A file is served from disk with
// http.ServeContent, which answers range requests, so a renderer can read a
// large model in parts.
func serveTyped(s source, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.present() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		if s.path == "" {
			_, _ = w.Write(s.bytes)
			return
		}
		f, err := os.Open(s.path)
		if err != nil {
			http.Error(w, "this side's file is gone: "+err.Error(), http.StatusGone)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.ServeContent(w, r, "", st.ModTime(), f)
	}
}

// withCSP blocks any external fetch from the served page: scripts and styles
// come only from this origin (styles allow inline because renderer bundles
// inject a <style> element), and no other resource type is permitted.
//
// blob: and data: are permitted for images and connect because they are
// same-document byte sources, not network egress. A renderer receives its
// file's bytes and may need to hand a decoded region of them to the browser as
// an image; the standard way is a blob:/data: URL, fetched back by the page
// itself. Denying those schemes doesn't stop a renderer from reaching the
// network (nothing here can) — it only makes embedded imagery silently fail to
// appear. This is a capability of the renderer contract, not an accommodation
// for any one format. Nothing about it permits bytes leaving the machine.
//
// A renderer may also decode off the main thread, in a worker built from a
// blob: URL of code this origin served. That is how gltf-scene decodes KTX2
// textures and Draco geometry. Both decoders compile WebAssembly, and Basis
// Universal's KTX2 transcoder also builds JavaScript functions at runtime with
// the Function constructor. worker-src blob: and 'unsafe-eval' (which covers
// WebAssembly compilation too) permit that. Neither is a way out: code built
// at runtime and a blob: worker both run under this same policy, connect-src
// included. The page itself still runs no inline or blob: script.
func withCSP(next http.Handler) http.Handler {
	const csp = "default-src 'none'; script-src 'self' 'unsafe-eval'; worker-src blob:; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self' data: blob:; " +
		"base-uri 'none'; form-action 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func tryOpen(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	// Best effort — headless machines have no browser; the URL is already printed.
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "forge: could not open a browser automatically: %v\n", err)
	}
}
