package main

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gogitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// A server with an ECDSA and an ed25519 host key, like forgehubcode.com, and a
// known_hosts holding only the ed25519 one, as ssh leaves it. forge clone must
// connect with a key file and through an agent, and still refuse a host whose
// key is wrong or not known.
func TestCloneSSHAsksForTheHostKeyTypeKnownHostsHolds(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edHost, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecHost, err := ssh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	addr := serveSSH(t, ecHost, edHost)

	dir := t.TempDir()
	keyFile, userKey := writeUserKey(t, dir)
	url := "ssh://forge@" + addr + "/o/r.git"

	writeKnownHosts := func(name string, keys ...ssh.PublicKey) {
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(knownhosts.Line([]string{knownhosts.Normalize(addr)}, k) + "\n")
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SSH_KNOWN_HOSTS", p)
	}
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ssh.NewPublicKey(otherPub)
	if err != nil {
		t.Fatal(err)
	}

	// The agent login is given no key file, so it can't fall back to one.
	logins := map[string]func() string{
		"key file": func() string { t.Setenv("SSH_AUTH_SOCK", ""); return keyFile },
		"agent": func() string {
			t.Setenv("SSH_AUTH_SOCK", serveAgent(t, dir, userKey))
			return filepath.Join(dir, "none")
		},
	}
	for login, use := range logins {
		t.Run(login, func(t *testing.T) {
			keyFile := use()

			writeKnownHosts("only-ed25519", edHost.PublicKey())
			if err := dialAsClone(url, keyFile); err != nil {
				t.Fatalf("known_hosts holds the server's ed25519 key, yet: %v", err)
			}

			writeKnownHosts("wrong-key", other)
			if err := dialAsClone(url, keyFile); err == nil || !strings.Contains(err.Error(), "mismatch") {
				t.Fatalf("a wrong ed25519 key in known_hosts must be refused, got %v", err)
			}

			writeKnownHosts("other-host")
			if err := dialAsClone(url, keyFile); err == nil || !strings.Contains(err.Error(), "unknown") {
				t.Fatalf("a host known_hosts doesn't list must be refused, got %v", err)
			}
		})
	}
}

// dialAsClone logs in the way go-git does for forge clone: the handshake and
// login only, with the ClientConfig the clone's auth gives.
func dialAsClone(url, keyFile string) error {
	opts, err := buildCloneOptions(url, "", keyFile, "")
	if err != nil {
		return err
	}
	auth, ok := opts.Auth.(gogitssh.AuthMethod)
	if !ok {
		return fmt.Errorf("auth is %T, not an SSH login", opts.Auth)
	}
	cfg, err := auth.ClientConfig()
	if err != nil {
		return err
	}
	addr := strings.TrimSuffix(strings.TrimPrefix(url, "ssh://forge@"), "/o/r.git")
	c, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return err
	}
	return c.Close()
}

func serveSSH(t *testing.T, hostKeys ...ssh.Signer) string {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
	}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					ch.Reject(ssh.Prohibited, "no channels")
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func writeUserKey(t *testing.T, dir string) (string, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(p, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, priv
}

func serveAgent(t *testing.T, dir string, key ed25519.PrivateKey) string {
	t.Helper()
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: key}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "agent.sock")
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = agent.ServeAgent(keyring, conn)
			}()
		}
	}()
	return sock
}

type sshConfigStub map[string]map[string]string

func (c sshConfigStub) Get(alias, key string) string { return c[alias][key] }

// The address known_hosts is read under must be the one go-git dials, or the
// key types asked for are another host's.
func TestSSHDialAddress(t *testing.T) {
	saved := gogitssh.DefaultSSHConfig
	t.Cleanup(func() { gogitssh.DefaultSSHConfig = saved })
	gogitssh.DefaultSSHConfig = sshConfigStub{
		"fh":      {"Hostname": "forgehubcode.com", "Port": "2200"},
		"fh-name": {"Hostname": "forgehubcode.com"},
	}
	for url, want := range map[string]string{
		"forge@forgehubcode.com:owner/repo.git":       "forgehubcode.com:22",
		"forgehubcode.com:owner/repo.git":             "forgehubcode.com:22",
		"ssh://forge@forgehubcode.com/owner/repo.git": "forgehubcode.com:22",
		"ssh://forge@forgehubcode.com:2222/o/r.git":   "forgehubcode.com:2222",
		"ssh://forge@[::1]:2222/o/r.git":              "[::1]:2222",
		"forge@fh:owner/repo.git":                     "forgehubcode.com:2200",
		"forge@fh-name:owner/repo.git":                "forgehubcode.com:22",
	} {
		if got, ok := sshDialAddress(url); !ok || got != want {
			t.Errorf("sshDialAddress(%q) = %q, %v; want %q", url, got, ok, want)
		}
	}
}
