package webdiff

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// serveT serves p as Serve does, on a listener of its own, and returns the
// page address it says; the server is closed when the test ends. It reads what
// serve writes from a pipe of its own: swapping os.Stdout would race with the
// server goroutine (go test -race).
func serveT(t *testing.T, p Payload) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	r, w := io.Pipe()
	go func() { _ = serve(ln, p, false, w) }()
	found := make(chan string, 1)
	go func() {
		re := regexp.MustCompile(`http://127\.0\.0\.1:\d+/[A-Za-z0-9_-]+/`)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			if m := re.FindString(sc.Text()); m != "" {
				found <- m
				break
			}
		}
		_, _ = io.Copy(io.Discard, r)
	}()
	select {
	case page := <-found:
		return page
	case <-time.After(10 * time.Second):
		t.Fatal("serve said no page address")
		return ""
	}
}

func get(t *testing.T, rawURL, host string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// The page is only at its token's path, and only for its own loopback name:
// another site can't guess the path, and a name it controls that resolves to
// 127.0.0.1 is turned away (ForgeHub#357).
func TestServeAnswersOnlyAtItsTokenAndItsOwnName(t *testing.T) {
	page := serveT(t, newTestPayload(t))
	u, _ := url.Parse(page)
	origin := "http://" + u.Host

	if resp, body := get(t, page+"blob/head", ""); resp.StatusCode != 200 || body != "head-bytes" {
		t.Fatalf("under the token: %d %q", resp.StatusCode, body)
	}
	if resp, body := get(t, page, ""); resp.StatusCode != 200 || !strings.Contains(body, `src="app.js"`) {
		t.Fatalf("the page: %d %q", resp.StatusCode, body)
	}
	for _, path := range []string{"/", "/blob/head", "/app.js", "/x" + u.Path} {
		if resp, _ := get(t, origin+path, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s without the token: %d, want 404", path, resp.StatusCode)
		}
	}
	if resp, _ := get(t, page+"blob/head", "evil.example:"+u.Port()); resp.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("another host name: %d, want 421", resp.StatusCode)
	}
	if resp, _ := get(t, page+"blob/head", "localhost:"+u.Port()); resp.StatusCode != 200 {
		t.Errorf("localhost: %d, want 200", resp.StatusCode)
	}
	if resp, _ := get(t, strings.TrimSuffix(page, "/"), ""); resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != u.Path {
		t.Errorf("the token without its slash: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

// Two servers never share a token.
func TestServeMakesANewTokenEachTime(t *testing.T) {
	a, b := serveT(t, newTestPayload(t)), serveT(t, newTestPayload(t))
	ua, _ := url.Parse(a)
	ub, _ := url.Parse(b)
	if ua.Path == ub.Path || len(ua.Path) < 20 {
		t.Fatalf("tokens %q and %q", ua.Path, ub.Path)
	}
}

// Nothing may frame forge's own page; with --embed, only the ForgeHub page's origin.
func TestFrameAncestors(t *testing.T) {
	p := newTestPayload(t)
	if csp := doGet(t, withCSP(p.embedOrigin(), p.handler()), "/").Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-ancestors 'none'") {
		t.Errorf("own tab: %s", csp)
	}
	p.EmbedURL = "https://forgehub.example/alice/art/commit/abc?x=1#y"
	if csp := doGet(t, withCSP(p.embedOrigin(), p.handler()), "/").Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp, "; frame-ancestors https://forgehub.example") {
		t.Errorf("embedded: %s", csp)
	}
}

// The page tells the page framing it, by its origin only, when it's ready.
func TestAppJSTellsOnlyTheEmbedder(t *testing.T) {
	p := newTestPayload(t)
	own, _ := io.ReadAll(doGet(t, withCSP("", p.handler()), "/app.js").Body)
	if !strings.Contains(string(own), `const embedder = "";`) {
		t.Errorf("own tab's app.js names an embedder:\n%s", own)
	}
	p.EmbedURL = "http://localhost:5174/alice/art/commit/abc"
	js, _ := io.ReadAll(doGet(t, withCSP(p.embedOrigin(), p.handler()), "/app.js").Body)
	for _, want := range []string{`const embedder = "http://localhost:5174";`, `postMessage({ type: "forge-diff", state, detail }, embedder)`, `tell("ready")`, `tell("failed", message)`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("app.js missing %s", want)
		}
	}
	if strings.Contains(string(js), `"/renderer.js"`) || strings.Contains(string(js), `fetch("/`) {
		t.Errorf("app.js uses an absolute address, which the token path breaks:\n%s", js)
	}
}

func TestEmbedFragmentAndURL(t *testing.T) {
	got := EmbedFragment("http://127.0.0.1:4242/tok/", "scans/my site.ply")
	if got != "forge=http%3A%2F%2F127.0.0.1%3A4242%2Ftok%2F&path=scans%2Fmy+site.ply" {
		t.Errorf("fragment %q", got)
	}
	for raw, ok := range map[string]bool{
		"https://forgehub.example/a/b/commit/c": true, "http://localhost:5174/a/b": true,
		"forgehub.example/a": false, "javascript:alert(1)": false, "file:///etc/passwd": false, "https://": false,
	} {
		if err := CheckEmbedURL(raw); (err == nil) != ok {
			t.Errorf("CheckEmbedURL(%q) = %v", raw, err)
		}
	}
}
