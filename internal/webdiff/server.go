// Package webdiff serves a locally-computed semantic diff to a loopback web
// page, rendered by an FHR renderer bundle. It is the local, zero-server
// equivalent of viewing a diff on ForgeHub: forge computes the StructuredDiff
// with the installed handler, then serves the renderer bundle + diff + blobs
// from 127.0.0.1 so nothing leaves the machine (SPEC-RENDERING.md §3b).
package webdiff

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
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

	// EmbedURL, when set, is the ForgeHub page that shows this diff in a frame
	// (ForgeHub#357): Serve opens it, with this server's address in the
	// fragment, instead of its own page, and only that page's origin may frame
	// this one. Empty: forge's own tab, which nothing may frame.
	EmbedURL string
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

// embedOrigin is the origin of EmbedURL ("https://forgehub.example"), or ""
// when there is none.
func (p Payload) embedOrigin() string {
	if p.EmbedURL == "" {
		return ""
	}
	u, err := url.Parse(p.EmbedURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// CheckEmbedURL says what's wrong with a page to show the diff in, or nil:
// it has to be an http(s) address with a host, since its origin is the one
// allowed to frame forge's page.
func CheckEmbedURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("--embed needs the address of a web page, such as https://forgehub.example/owner/repo/commit/abc, not %q", raw)
	}
	return nil
}

// Serve starts the loopback server, prints the URL, tries to open a browser,
// and blocks serving requests until the process is interrupted.
//
// The page lives under a path no one else knows, a random token, and answers
// only requests addressed to this server by its loopback name. So another
// site the browser has open can't read the diff: it can't guess the path, and
// a name it controls that resolves to 127.0.0.1 (DNS rebinding) is turned away.
func Serve(p Payload, openBrowser bool) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("starting local server: %w", err)
	}
	return serve(ln, p, openBrowser, os.Stdout)
}

// serve is Serve on a listener it's given, saying where the page is on out.
func serve(ln net.Listener, p Payload, openBrowser bool, out io.Writer) error {
	token, err := newToken()
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	page := fmt.Sprintf("http://%s/%s/", addr, token)

	srv := &http.Server{Handler: guard(addr, token, withCSP(p.embedOrigin(), p.handler()))}

	subject := p.FilePath
	if p.Compare != "" {
		subject += " (" + p.Compare + ")"
	}
	if p.EmbedURL != "" {
		shown := p.EmbedURL + "#" + EmbedFragment(page, p.FilePath)
		fmt.Fprintf(out, "forge diff for %s — computed locally, shown on:\n\n    %s\n\nand served at:\n\n    %s\n\n", subject, p.EmbedURL, page)
		fmt.Fprintln(out, "Press Ctrl-C to stop.")
		if openBrowser {
			tryOpen(shown)
		}
		return srv.Serve(ln)
	}
	fmt.Fprintf(out, "forge diff for %s — computed locally, served at:\n\n    %s\n\n", subject, page)
	fmt.Fprintln(out, "Press Ctrl-C to stop.")
	if openBrowser {
		tryOpen(page)
	}
	return srv.Serve(ln)
}

// EmbedFragment is what forge adds to the ForgeHub page it opens: its own
// page's address and the file it shows. A fragment never leaves the browser,
// so ForgeHub's server never learns the token.
func EmbedFragment(page, path string) string {
	return "forge=" + url.QueryEscape(page) + "&path=" + url.QueryEscape(path)
}

// newToken is the path a page is served under: 128 random bits.
func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("making the page's token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// guard answers only requests to this server's own loopback address, under
// /<token>/; everything else is not found. "/<token>" alone is sent on to
// "/<token>/", so the page's relative addresses resolve under it.
func guard(addr, token string, next http.Handler) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	hosts := map[string]bool{addr: true, "localhost:" + port: true}
	prefix := "/" + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[r.Host] {
			http.Error(w, "this server answers only to its own loopback address", http.StatusMisdirectedRequest)
			return
		}
		if r.URL.Path == prefix {
			http.Redirect(w, r, prefix+"/", http.StatusMovedPermanently)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, prefix+"/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + rest
		r2.URL.RawPath = ""
		next.ServeHTTP(w, r2)
	})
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
		fmt.Fprintf(w, appJS, jsString(mode), p.blobsJSON(), p.previewsJS(), jsString(p.embedOrigin()))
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
//
// frame-ancestors: only the ForgeHub page the diff was opened for may frame
// it (embedOrigin), and nothing may when there is none.
func withCSP(embedOrigin string, next http.Handler) http.Handler {
	ancestors := "'none'"
	if embedOrigin != "" {
		ancestors = embedOrigin
	}
	csp := "default-src 'none'; script-src 'self' 'unsafe-eval'; worker-src blob:; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self' data: blob:; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors " + ancestors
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
