//go:build go1.27

package sshclient

import (
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// These tests reproduce the exact scenario from the security report with a
// real ML-DSA-44 + Ed25519 host key (the ssh-mldsa44-ed25519 key type that
// OpenSSH 10.6 writes to known_hosts). x/crypto only implements the ML-DSA
// algorithms when built with Go 1.27+, hence the build constraint.

func newCompositeSigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		t.Fatalf("generate %s key: %v", ssh.KeyAlgoMLDSA44Ed25519, err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatalf("signer for %s key: %v", ssh.KeyAlgoMLDSA44Ed25519, err)
	}
	if signer.PublicKey().Type() != ssh.KeyAlgoMLDSA44Ed25519 {
		t.Fatalf("unexpected key type %q", signer.PublicKey().Type())
	}
	return signer
}

func TestConnectMLDSAHostKeyRecordedInKnownHosts(t *testing.T) {
	home := setTestHome(t)
	serverKey := newCompositeSigner(t)
	srv := startTestSSHServer(t, []ssh.Signer{serverKey}, "vault-secret")

	line := authorizedKeyLine(hostFieldFor(srv.host, srv.port), serverKey.PublicKey())
	if !strings.Contains(line, " "+ssh.KeyAlgoMLDSA44Ed25519+" ") {
		t.Fatalf("expected an ssh-mldsa44-ed25519 known_hosts line, got: %s", line)
	}
	writeTestKnownHosts(t, home, line)

	if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
		t.Fatalf("server with a recorded %s host key was refused: %v", ssh.KeyAlgoMLDSA44Ed25519, err)
	}
	if n := srv.authAttempts.Load(); n != 1 {
		t.Errorf("expected 1 authentication attempt, got %d", n)
	}
}

func TestConnectRejectsWrongMLDSAHostKey(t *testing.T) {
	home := setTestHome(t)
	serverKey := newCompositeSigner(t)
	srv := startTestSSHServer(t, []ssh.Signer{serverKey}, "vault-secret")

	// A different ML-DSA key is recorded for this host.
	writeTestKnownHosts(t, home,
		authorizedKeyLine(hostFieldFor(srv.host, srv.port), newCompositeSigner(t).PublicKey()))

	_, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id")
	if err == nil {
		t.Fatal("connection succeeded despite an ML-DSA host key mismatch")
	}
	if !strings.Contains(err.Error(), "does not match") {
		t.Errorf("expected a host key mismatch error, got: %v", err)
	}
	if n := srv.authAttempts.Load(); n != 0 {
		t.Errorf("credentials were sent to an unverified server: %d authentication attempt(s)", n)
	}
}

func TestConnectMultiKeyServerWithMLDSA(t *testing.T) {
	t.Run("only ed25519 recorded, server offers mldsa and ed25519", func(t *testing.T) {
		home := setTestHome(t)
		mldsaKey := newCompositeSigner(t)
		edKey := newEd25519Signer(t)
		srv := startTestSSHServer(t, []ssh.Signer{mldsaKey, edKey}, "vault-secret")

		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), edKey.PublicKey()))

		if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
			t.Fatalf("multi-key server with only ed25519 recorded was refused: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 1 {
			t.Errorf("expected 1 authentication attempt, got %d", n)
		}
	})

	t.Run("only mldsa recorded, server offers mldsa and ed25519", func(t *testing.T) {
		home := setTestHome(t)
		mldsaKey := newCompositeSigner(t)
		edKey := newEd25519Signer(t)
		srv := startTestSSHServer(t, []ssh.Signer{mldsaKey, edKey}, "vault-secret")

		writeTestKnownHosts(t, home,
			authorizedKeyLine(hostFieldFor(srv.host, srv.port), mldsaKey.PublicKey()))

		if _, err := Exec(testCreds(srv.host, srv.port, "vault-secret"), "id"); err != nil {
			t.Fatalf("multi-key server with only ml-dsa recorded was refused: %v", err)
		}
		if n := srv.authAttempts.Load(); n != 1 {
			t.Errorf("expected 1 authentication attempt, got %d", n)
		}
	})
}
