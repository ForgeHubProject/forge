package main

import (
	"strings"
	"testing"
)

// --embed shows a --web diff on a ForgeHub page (ForgeHub#357): it needs --web,
// and the address of a page, whose origin is the one allowed to frame forge's.
func TestEmbedNeedsWebAndAPage(t *testing.T) {
	newHistoryRepo(t)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"diff without --web":    {[]string{"--embed", "https://forgehub.example/a/b", "HEAD~1", "HEAD", "asset.unit"}, "add --web"},
		"diff with no page":     {[]string{"--web", "--no-open", "--embed", "ftp://forgehub.example/a", "HEAD~1", "HEAD", "asset.unit"}, "--embed needs the address of a web page"},
		"diff with a bare host": {[]string{"--web", "--no-open", "--embed", "forgehub.example/a", "HEAD~1", "HEAD", "asset.unit"}, "--embed needs the address of a web page"},
	} {
		_, err := runForge(t, diffCmd(), c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"show without --web": {[]string{"--embed", "https://forgehub.example/a/b", "HEAD", "--", "asset.unit"}, "add --web"},
		"show with no page":  {[]string{"--web", "--no-open", "--embed", "javascript:alert(1)", "HEAD", "--", "asset.unit"}, "--embed needs the address of a web page"},
	} {
		_, err := runForge(t, showCmd(), c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}
