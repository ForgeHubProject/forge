package main

import "testing"

func TestIsSSHURL(t *testing.T) {
	for url, want := range map[string]bool{
		"git@github.com:owner/repo.git":             true,
		"forge@forgehubcode.com:owner/repo.git":     true,
		"ssh://forge@forgehubcode.com:2222/o/r.git": true,
		"https://forgehubcode.com/git/o/r.git":      false,
		"/tmp/repo":                                 false,
	} {
		if got := isSSHURL(url); got != want {
			t.Errorf("isSSHURL(%q) = %v, want %v", url, got, want)
		}
	}
}

func TestSSHUser(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:owner/repo.git":              "git",
		"forge@forgehubcode.com:owner/repo.git":      "forge",
		"ssh://custom@forgehubcode.com:2222/o/r.git": "custom",
		"ssh://forgehubcode.com:2222/o/r.git":        "forge",
	} {
		if got := sshUser(url); got != want {
			t.Errorf("sshUser(%q) = %q, want %q", url, got, want)
		}
	}
}
