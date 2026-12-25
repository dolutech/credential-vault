package sshclient

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"credential-vault/internal/store"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// ---------------------------------------------------------------------------
// In-process SSH server used to exercise the full handshake/auth path.
// ---------------------------------------------------------------------------

type testSSHServer struct {
	host         string
	port         int
	authAttempts atomic.Int32
}

func (s *testSSHServer) addr() string {
	return net.JoinHostPort(s.host, strconv.Itoa(s.port))
}

func startTestSSHServer(t *testing.T, hostKeys []ssh.Signer, password string) *testSSHServer {
	t.Helper()
	s := &testSSHServer{host: "127.0.0.1"}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			s.authAttempts.Add(1)
			if string(pass) == password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid password")
		},
	}
	for _, k := range hostKeys {
		cfg.AddHostKey(k)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.port = ln.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					conn.Close()
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						newCh.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, requests, err := newCh.Accept()
					if err != nil {
						continue
					}
					go func() {
						for req := range requests {
							switch req.Type {
							case "exec":
								req.Reply(true, nil)
								ch.Write([]byte("ok\n"))
								ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								ch.Close()
							default:
								req.Reply(true, nil)
							}
						}
					}()
				}
			}()
		}
	}()
	return s
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newEd25519Signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newECDSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newRSASigner(t *testing.T) ssh.Signer {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

// authorizedKeyLine formats "hostpattern keytype base64blob" the way
// OpenSSH writes known_hosts entries.
func authorizedKeyLine(hostField string, key ssh.PublicKey) string {
	return hostField + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

// hostFieldFor returns the known_hosts host field for host:port.
func hostFieldFor(host string, port int) string {
	if port == 22 {
		return host
	}
	return "[" + host + "]:" + strconv.Itoa(port)
}

// setTestHome points HOME (and USERPROFILE on Windows) at a temp dir and
// returns its path.
func setTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// writeTestKnownHosts writes ~/.ssh/known_hosts under home with the given
// lines.
func writeTestKnownHosts(t *testing.T, home string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "known_hosts")
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testCreds(host string, port int, password string) *store.ServerCredentials {
	return &store.ServerCredentials{Host: host, Port: port, User: "root", Password: password}
}

// unknownKeyTypeLine returns a known_hosts line using a key algorithm this
// build cannot parse, like the ssh-mldsa44-ed25519 lines OpenSSH 10.6
// writes. It must never disable verification of the other entries.
func unknownKeyTypeLine(hostField string) string {
	blob := append([]byte("ssh-future-ed25519"), make([]byte, 32)...)
	return hostField + " ssh-future-ed25519 " + base64.StdEncoding.EncodeToString(blob)
}

// ---------------------------------------------------------------------------
// Host key verification: fail-closed behavior
// ---------------------------------------------------------------------------

func TestConnectFailsClosedWhenKnownHostsIsMissing(t *testing.T) {
	setTestHome(t)
	srv := startTestSSHServer(t, []ssh.Signer{newEd25519Signer(t)}, "vault-secret")

	_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err == nil {
		t.Fatal("connection succeeded without a known_hosts file: host key verification was skipped")
	}
	if !strings.Contains(err.Error(), "known_hosts") || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("error should explain that known_hosts is missing, got: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
	}
}

func TestConnectRejectsUnrecordedHost(t *testing.T) {
	home := setTestHome(t)
	srv := startTestSSHServer(t, []ssh.Signer{newEd25519Signer(t)}, "vault-secret")

	// known_hosts exists, but only records a different host.
	writeTestKnownHosts(t, home, authorizedKeyLine("other.example", newEd25519Signer(t).PublicKey()))

	_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err == nil {
		t.Fatal("connection succeeded for a host that is not recorded in known_hosts")
	}
	if !strings.Contains(err.Error(), "not recorded") {
		t.Errorf("error should explain that the host is not recorded, got: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
	}
}

func TestConnectRejectsWrongHostKey(t *testing.T) {
	home := setTestHome(t)
	srv := startTestSSHServer(t, []ssh.Signer{newEd25519Signer(t)}, "vault-secret")

	// The recorded key for this host does not match the server's key.
	writeTestKnownHosts(t, home,
		authorizedKeyLine(hostFieldFor(srv.host, srv.port), newEd25519Signer(t).PublicKey()))

	_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err == nil {
		t.Fatal("connection succeeded despite a host key mismatch")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("error should explain the host key mismatch, got: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
	}
}

func TestConnectAcceptsRecordedHostKey(t *testing.T) {
	home := setTestHome(t)
	serverKey := newEd25519Signer(t)
	srv := startTestSSHServer(t, []ssh.Signer{serverKey}, "vault-secret")

	writeTestKnownHosts(t, home,
		authorizedKeyLine(hostFieldFor(srv.host, srv.port), serverKey.PublicKey()))

	res, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err != nil {
		t.Fatalf("connection with a recorded host key failed: %v", err)
	}
	if res.ExitCode != 0 || !strings.Contains(res.Stdout, "ok") {
		t.Errorf("unexpected command result: %+v", res)
	}
	if n := srv.authAttempts.Load(); n != 1 {
		t.Errorf("expected 1 authentication attempt, got %d", n)
	}
}

// Regression for the reported vulnerability: a single known_hosts line with
// a key type the library does not know (e.g. ssh-mldsa44-ed25519 written by
// OpenSSH 10.6) must not disable verification of every host.
func TestUnknownKeyTypeLineDoesNotDisableVerification(t *testing.T) {
	t.Run("wrong host key is still rejected", func(t *testing.T) {
		home := setTestHome(t)
		srv := startTestSSHServer(t, []ssh.Signer{newEd25519Signer(t)}, "vault-secret")

		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), newEd25519Signer(t).PublicKey()),
			unknownKeyTypeLine("other.example"),
		)

		_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
		if err == nil {
			t.Fatal("connection succeeded: the unknown key type line disabled host key verification")
		}
		if !strings.Contains(err.Error(), "does not match") {
			t.Errorf("expected a host key mismatch error, got: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 0 {
			t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
		}
	})

	t.Run("correct host key is still accepted", func(t *testing.T) {
		home := setTestHome(t)
		serverKey := newEd25519Signer(t)
		srv := startTestSSHServer(t, []ssh.Signer{serverKey}, "vault-secret")

		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), serverKey.PublicKey()),
			unknownKeyTypeLine("other.example"),
		)

		if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
			t.Fatalf("connection with a recorded host key failed: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 1 {
			t.Errorf("expected 1 authentication attempt, got %d", n)
		}
	})

	t.Run("file with only unknown lines fails closed", func(t *testing.T) {
		home := setTestHome(t)
		srv := startTestSSHServer(t, []ssh.Signer{newEd25519Signer(t)}, "vault-secret")

		writeTestKnownHosts(t, home, unknownKeyTypeLine(hostFieldFor(srv.host, srv.port)))

		_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
		if err == nil {
			t.Fatal("connection succeeded with no usable known_hosts entries: verification was skipped")
		}
		if !strings.Contains(err.Error(), "cannot verify SSH host key") {
			t.Errorf("error should explain that host key verification is unavailable, got: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 0 {
			t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
		}
	})
}

func TestConnectRejectsRevokedHostKey(t *testing.T) {
	home := setTestHome(t)
	serverKey := newEd25519Signer(t)
	srv := startTestSSHServer(t, []ssh.Signer{serverKey}, "vault-secret")

	writeTestKnownHosts(t, home,
		"@revoked "+authorizedKeyLine(hostFieldFor(srv.host, srv.port), serverKey.PublicKey()))

	_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err == nil {
		t.Fatal("connection succeeded with a revoked host key")
	}
	if !strings.Contains(err.Error(), "revoked") {
		t.Errorf("error should explain that the host key is revoked, got: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
	}
}

// Regression for servers that offer several host keys: when only one of the
// recorded key types is in known_hosts, the connection must succeed instead
// of failing with a mismatch on the library's default algorithm preference.
func TestConnectMultiKeyServerNegotiatesRecordedKeyType(t *testing.T) {
	t.Run("ed25519 recorded, server offers ecdsa and ed25519", func(t *testing.T) {
		home := setTestHome(t)
		ecdsaKey := newECDSASigner(t)
		edKey := newEd25519Signer(t)
		srv := startTestSSHServer(t, []ssh.Signer{ecdsaKey, edKey}, "vault-secret")

		// Only the Ed25519 key is recorded, as an OpenSSH client would do.
		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), edKey.PublicKey()))

		if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
			t.Fatalf("multi-key server with a recorded ed25519 key was refused: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 1 {
			t.Errorf("expected 1 authentication attempt, got %d", n)
		}
	})

	t.Run("ecdsa recorded, server offers ecdsa and ed25519", func(t *testing.T) {
		home := setTestHome(t)
		ecdsaKey := newECDSASigner(t)
		edKey := newEd25519Signer(t)
		srv := startTestSSHServer(t, []ssh.Signer{ecdsaKey, edKey}, "vault-secret")

		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), ecdsaKey.PublicKey()))

		if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
			t.Fatalf("multi-key server with a recorded ecdsa key was refused: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 1 {
			t.Errorf("expected 1 authentication attempt, got %d", n)
		}
	})
}

func TestConnectHashedKnownHostsEntry(t *testing.T) {
	home := setTestHome(t)
	ecdsaKey := newECDSASigner(t)
	edKey := newEd25519Signer(t)
	srv := startTestSSHServer(t, []ssh.Signer{ecdsaKey, edKey}, "vault-secret")

	// OpenSSH hash_host output: hash of the normalized host field.
	hostField := knownhosts.HashHostname(hostFieldFor(srv.host, srv.port))
	writeTestKnownHosts(t, home, authorizedKeyLine(hostField, edKey.PublicKey()))

	if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
		t.Fatalf("hashed known_hosts entry was refused: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 1 {
		t.Errorf("expected 1 authentication attempt, got %d", n)
	}
}

// ---------------------------------------------------------------------------
// known_hosts algorithm selection
// ---------------------------------------------------------------------------

func TestHostKeyAlgorithmsFromReader(t *testing.T) {
	ed := newEd25519Signer(t)
	ec := newECDSASigner(t)
	rsaKey := newRSASigner(t)

	edLine := func(hostField string) string { return authorizedKeyLine(hostField, ed.PublicKey()) }
	ecLine := func(hostField string) string { return authorizedKeyLine(hostField, ec.PublicKey()) }
	rsaLine := func(hostField string) string { return authorizedKeyLine(hostField, rsaKey.PublicKey()) }

	tests := []struct {
		name  string
		lines []string
		host  string
		port  string
		want  []string
	}{
		{
			name:  "plain host on port 22",
			lines: []string{edLine("example.com")},
			host:  "example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "non-default port uses bracketed host field",
			lines: []string{edLine("[example.com]:2222")},
			host:  "example.com",
			port:  "2222",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "port 22 entry does not match other ports",
			lines: []string{edLine("example.com")},
			host:  "example.com",
			port:  "2222",
			want:  nil,
		},
		{
			name:  "wildcard matches subdomain",
			lines: []string{edLine("*.example.com")},
			host:  "web.example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "wildcard does not match other domains",
			lines: []string{edLine("*.example.com")},
			host:  "example.com.evil.net",
			port:  "22",
			want:  nil,
		},
		{
			name:  "negated pattern excludes host",
			lines: []string{edLine("*.example.com,!bad.example.com")},
			host:  "bad.example.com",
			port:  "22",
			want:  nil,
		},
		{
			name:  "negated pattern still matches other hosts",
			lines: []string{edLine("*.example.com,!bad.example.com")},
			host:  "ok.example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "hashed host name",
			lines: []string{edLine(knownhosts.HashHostname("example.com"))},
			host:  "example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "hashed host name with port",
			lines: []string{edLine(knownhosts.HashHostname("[example.com]:2222"))},
			host:  "example.com",
			port:  "2222",
			want:  []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "hashed host name does not match other host",
			lines: []string{edLine(knownhosts.HashHostname("example.com"))},
			host:  "other.example.com",
			port:  "22",
			want:  nil,
		},
		{
			name:  "rsa key type offers sha2 algorithms first",
			lines: []string{rsaLine("example.com")},
			host:  "example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA},
		},
		{
			name:  "multiple key types keep file order and are deduplicated",
			lines: []string{edLine("example.com"), ecLine("example.com"), edLine("example.com")},
			host:  "example.com",
			port:  "22",
			want:  []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256},
		},
		{
			name:  "cert authority adds certificate algorithms",
			lines: []string{"@cert-authority *.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ed.PublicKey())))},
			host:  "web.example.com",
			port:  "22",
			want:  []string{ssh.CertAlgoED25519v01},
		},
		{
			name:  "revoked entry grants no algorithms",
			lines: []string{"@revoked " + edLine("example.com")},
			host:  "example.com",
			port:  "22",
			want:  nil,
		},
		{
			name: "invalid and unknown lines are skipped",
			lines: []string{
				"",
				"# comment",
				"not a valid line",
				"other.example ssh-future-ed25519 " + base64.StdEncoding.EncodeToString(append([]byte("ssh-future-ed25519"), make([]byte, 32)...)),
				edLine("example.com"),
			},
			host: "example.com",
			port: "22",
			want: []string{ssh.KeyAlgoED25519},
		},
		{
			name:  "ipv6 host with port",
			lines: []string{edLine("[::1]:2222")},
			host:  "::1",
			port:  "2222",
			want:  []string{ssh.KeyAlgoED25519},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := strings.Join(tc.lines, "\n") + "\n"
			got, err := hostKeyAlgorithmsFromReader(strings.NewReader(content), tc.host, tc.port)
			if err != nil {
				t.Fatalf("hostKeyAlgorithmsFromReader returned error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("hostKeyAlgorithmsFromReader = %v, want %v", got, tc.want)
			}
		})
	}
}
