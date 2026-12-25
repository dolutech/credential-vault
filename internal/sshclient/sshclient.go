// Package sshclient provides SSH connectivity for the credential vault.
// It connects using credentials from the vault (never exposed to the LLM)
// and executes commands remotely.
package sshclient

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"credential-vault/internal/store"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// ConnectTimeout is the maximum time to wait for an SSH connection.
const ConnectTimeout = 30 * time.Second

// ExecResult holds the output of a remote command execution.
type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// knownHostsPath returns the path to the user's OpenSSH known_hosts file.
func knownHostsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot locate the user's ~/.ssh/known_hosts file: %w", err)
	}
	return filepath.Join(home, ".ssh", "known_hosts"), nil
}

// hostKeyPolicy is the host key verification policy for one connection:
// the callback that verifies the key plus the host key algorithms to offer
// for the target host.
type hostKeyPolicy struct {
	callback   ssh.HostKeyCallback
	algorithms []string
	path       string // known_hosts file used, for error messages
}

// sshCommandHint returns a copy-pasteable OpenSSH command the user can run
// to record the server's host key in known_hosts.
func sshCommandHint(user, host string, port int) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == 22 {
		return fmt.Sprintf("ssh %s@%s", user, host)
	}
	return fmt.Sprintf("ssh -p %d %s@%s", port, user, host)
}

// newHostKeyPolicy builds the host key verification policy for the given
// host and port from the user's ~/.ssh/known_hosts file.
//
// Verification is fail-closed: if known_hosts cannot be located, read or
// parsed, an error is returned and the connection is never attempted
// without verification. A missing known_hosts file is NOT treated as
// "trust any host key" — the user must connect once with OpenSSH to record
// the host's key.
//
// The returned algorithms restrict key exchange to key types that are
// actually recorded for this host, mirroring OpenSSH. This keeps servers
// that offer several host keys (e.g. ECDSA and Ed25519) working when only
// one of their keys is in known_hosts, instead of failing with a mismatch
// on the library's default algorithm preference.
func newHostKeyPolicy(user, host string, port int) (*hostKeyPolicy, error) {
	path, err := knownHostsPath()
	if err != nil {
		return nil, err
	}

	callback, err := knownhosts.New(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf(
				"SSH host key verification requires %s, but the file does not exist. "+
					"Run `%s` once to record the server's host key, then retry: %w",
				path, sshCommandHint(user, host, port), err)
		}
		return nil, fmt.Errorf(
			"cannot verify SSH host key using %s: %w. Ensure the file is readable and contains "+
				"at least one valid entry, fix or remove invalid entries, or run `%s` to re-record the host key",
			path, err, sshCommandHint(user, host, port))
	}

	algorithms, err := hostKeyAlgorithms(path, host, strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("cannot read SSH host keys from %s: %w", path, err)
	}

	return &hostKeyPolicy{
		callback:   callback,
		algorithms: algorithms,
		path:       path,
	}, nil
}

// connectError adds actionable context to SSH connection errors, in
// particular host key verification failures.
func (p *hostKeyPolicy) connectError(addr, user, host string, port int, err error) error {
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		cmd := sshCommandHint(user, host, port)
		if len(keyErr.Want) == 0 {
			return fmt.Errorf(
				"SSH host key verification failed: the host key for %s is not recorded in %s. "+
					"Run `%s` once to record it, then retry: %w",
				addr, p.path, cmd, err)
		}
		return fmt.Errorf(
			"SSH host key verification failed: the host key presented by %s does not match "+
				"the key(s) recorded in %s. If the server was legitimately re-keyed, "+
				"run `%s` to verify and update the entry; otherwise do not trust this server: %w",
			addr, p.path, cmd, err)
	}
	var revokedErr *knownhosts.RevokedError
	if errors.As(err, &revokedErr) {
		return fmt.Errorf("SSH host key verification failed: the host key for %s is revoked in %s: %w",
			addr, p.path, err)
	}
	return fmt.Errorf("failed to connect to %s: %w", addr, err)
}

// createCertSigner wraps a private key signer with an SSH certificate,
// enabling certificate-based SSH authentication.
func createCertSigner(signer ssh.Signer, certPEM string) (ssh.Signer, error) {
	// Parse the OpenSSH certificate from PEM format
	cert, _, _, _, err := ssh.ParseAuthorizedKey([]byte(certPEM))
	if err != nil {
		return nil, fmt.Errorf("failed to parse certificate: %w", err)
	}

	// Ensure it's actually a certificate
	certKey, ok := cert.(*ssh.Certificate)
	if !ok {
		return nil, fmt.Errorf("the provided key is not an SSH certificate")
	}

	// Create a CertSigner that combines the private key with the certificate
	certSigner, err := ssh.NewCertSigner(certKey, signer)
	if err != nil {
		return nil, fmt.Errorf("failed to create certificate signer: %w", err)
	}

	return certSigner, nil
}

// Connect establishes an SSH session using the provided credentials.
func Connect(creds *store.ServerCredentials) (*ssh.Session, error) {
	if creds.Host == "" {
		return nil, fmt.Errorf("server host is empty")
	}
	if creds.User == "" {
		return nil, fmt.Errorf("server user is empty")
	}

	port := creds.Port
	if port == 0 {
		port = 22
	}

	authMethods := []ssh.AuthMethod{}

	// Determine private key content: inline content or read from file path
	keyContent := creds.PrivateKey
	if keyContent == "" && creds.PrivateKeyPath != "" {
		data, err := os.ReadFile(creds.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read private key file '%s': %w", creds.PrivateKeyPath, err)
		}
		keyContent = string(data)
	}

	// Parse private key (with or without passphrase) and optional certificate
	if keyContent != "" {
		var signer ssh.Signer
		var err error

		if creds.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(keyContent), []byte(creds.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(keyContent))
		}
		if err != nil {
			return nil, fmt.Errorf("failed to parse private key: %w", err)
		}

		// If a certificate is provided, wrap the signer with the certificate
		if creds.Certificate != "" {
			certSigner, certErr := createCertSigner(signer, creds.Certificate)
			if certErr != nil {
				return nil, fmt.Errorf("failed to use SSH certificate: %w", certErr)
			}
			authMethods = append(authMethods, ssh.PublicKeys(certSigner))
		} else {
			authMethods = append(authMethods, ssh.PublicKeys(signer))
		}
	}

	if creds.Password != "" {
		authMethods = append(authMethods, ssh.Password(creds.Password))
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no authentication method available (neither password nor private key is set)")
	}

	// Host key verification is mandatory and fail-closed. Never fall back to
	// ssh.InsecureIgnoreHostKey(): credentials must not be offered to an
	// unverified server.
	policy, err := newHostKeyPolicy(creds.User, creds.Host, port)
	if err != nil {
		return nil, err
	}

	config := &ssh.ClientConfig{
		User:              creds.User,
		Auth:              authMethods,
		HostKeyCallback:   policy.callback,
		HostKeyAlgorithms: policy.algorithms,
		Timeout:           ConnectTimeout,
	}

	addr := net.JoinHostPort(creds.Host, fmt.Sprintf("%d", port))
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return nil, policy.connectError(addr, creds.User, creds.Host, port, err)
	}

	session, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("failed to create SSH session: %w", err)
	}

	return session, nil
}

// Exec connects to the server and executes the given command.
// Returns stdout, stderr, and exit code.
func Exec(creds *store.ServerCredentials, command string) (*ExecResult, error) {
	session, err := Connect(creds)
	if err != nil {
		return nil, err
	}
	defer session.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	session.Stdout = &stdoutBuf
	session.Stderr = &stderrBuf

	// Use CombinedOutput approach for better error handling
	err = session.Run(command)
	result := &ExecResult{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
	}
	if err != nil {
		if exitErr, ok := err.(*ssh.ExitError); ok {
			result.ExitCode = exitErr.ExitStatus()
		} else {
			return result, fmt.Errorf("command execution failed: %w", err)
		}
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// known_hosts host key algorithm selection
//
// The functions below read ~/.ssh/known_hosts to find which key types are
// recorded for the target host. The resulting algorithm list is passed to
// ssh.ClientConfig.HostKeyAlgorithms so the key exchange negotiates a key
// type that is actually present in known_hosts. Verification itself is
// always performed by the knownhosts callback; this parsing only chooses
// which host key types are requested from the server.
// ---------------------------------------------------------------------------

// hostKeyAlgorithmsByType maps a key type recorded in known_hosts to the
// host key algorithms that negotiate it. RSA keys are negotiated with the
// SHA-2 signature algorithms first, like OpenSSH does, with the legacy
// ssh-rsa kept as a last resort.
var hostKeyAlgorithmsByType = map[string][]string{
	ssh.KeyAlgoRSA:            {ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA},
	ssh.KeyAlgoED25519:        {ssh.KeyAlgoED25519},
	ssh.KeyAlgoECDSA256:       {ssh.KeyAlgoECDSA256},
	ssh.KeyAlgoECDSA384:       {ssh.KeyAlgoECDSA384},
	ssh.KeyAlgoECDSA521:       {ssh.KeyAlgoECDSA521},
	ssh.KeyAlgoSKED25519:      {ssh.KeyAlgoSKED25519},
	ssh.KeyAlgoSKECDSA256:     {ssh.KeyAlgoSKECDSA256},
	ssh.KeyAlgoMLDSA44:        {ssh.KeyAlgoMLDSA44},
	ssh.KeyAlgoMLDSA65:        {ssh.KeyAlgoMLDSA65},
	ssh.KeyAlgoMLDSA87:        {ssh.KeyAlgoMLDSA87},
	ssh.KeyAlgoMLDSA44Ed25519: {ssh.KeyAlgoMLDSA44Ed25519},
}

// certHostKeyAlgorithmsByType maps the type of a @cert-authority key to the
// host certificate algorithms it can sign.
var certHostKeyAlgorithmsByType = map[string][]string{
	ssh.KeyAlgoRSA:            {ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSAv01},
	ssh.KeyAlgoED25519:        {ssh.CertAlgoED25519v01},
	ssh.KeyAlgoECDSA256:       {ssh.CertAlgoECDSA256v01},
	ssh.KeyAlgoECDSA384:       {ssh.CertAlgoECDSA384v01},
	ssh.KeyAlgoECDSA521:       {ssh.CertAlgoECDSA521v01},
	ssh.KeyAlgoSKED25519:      {ssh.CertAlgoSKED25519v01},
	ssh.KeyAlgoSKECDSA256:     {ssh.CertAlgoSKECDSA256v01},
	ssh.KeyAlgoMLDSA44:        {ssh.CertAlgoMLDSA44v01Go},
	ssh.KeyAlgoMLDSA65:        {ssh.CertAlgoMLDSA65v01Go},
	ssh.KeyAlgoMLDSA87:        {ssh.CertAlgoMLDSA87v01Go},
	ssh.KeyAlgoMLDSA44Ed25519: {ssh.CertAlgoMLDSA44Ed25519},
}

// hostKeyAlgorithms returns the host key algorithms to offer for host:port
// based on the key types recorded in the given known_hosts file. It returns
// nil when the file has no usable entry for this host (the library defaults
// are then offered and the callback rejects the unrecorded key).
func hostKeyAlgorithms(path, host, port string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return hostKeyAlgorithmsFromReader(f, host, port)
}

func hostKeyAlgorithmsFromReader(r io.Reader, host, port string) ([]string, error) {
	target := knownHostAddr{host: host, port: port}
	var algorithms []string
	add := func(algos []string) {
		for _, a := range algos {
			if !slices.Contains(algorithms, a) {
				algorithms = append(algorithms, a)
			}
		}
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.Trim(scanner.Text(), " \t\r")
		if line == "" || line[0] == '#' {
			continue
		}

		fields := strings.Fields(line)
		marker := ""
		if strings.HasPrefix(fields[0], "@") {
			marker = fields[0]
			fields = fields[1:]
		}
		if len(fields) < 3 {
			continue
		}

		hostField, keyType, keyBlob := fields[0], fields[1], fields[2]

		// Unparseable lines are skipped, matching knownhosts.New, which
		// ignores invalid lines (and fails only if no valid entry remains).
		if !knownHostMatches(hostField, target) {
			continue
		}
		key, err := parseKnownHostKey(keyType, keyBlob)
		if err != nil {
			continue
		}

		switch marker {
		case "@revoked":
			// Revocation never grants acceptance; the callback enforces it.
			continue
		case "@cert-authority":
			add(certHostKeyAlgorithmsByType[key.Type()])
		case "":
			add(hostKeyAlgorithmsByType[key.Type()])
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return algorithms, nil
}

// parseKnownHostKey parses the key type and base64 blob of a known_hosts
// entry the same way knownhosts does: the decoded key must exist and its
// type must match the recorded type.
func parseKnownHostKey(keyType, keyBlob string) (ssh.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(keyBlob)
	if err != nil {
		return nil, err
	}
	key, err := ssh.ParsePublicKey(raw)
	if err != nil {
		return nil, err
	}
	if key.Type() != keyType {
		return nil, fmt.Errorf("known_hosts key type mismatch: got %q, want %q", key.Type(), keyType)
	}
	return key, nil
}

// knownHostAddr is the host:port pair matched against known_hosts patterns.
type knownHostAddr struct {
	host, port string
}

// String formats the address the way OpenSSH writes it in known_hosts.
func (a knownHostAddr) String() string {
	h := a.host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	return h + ":" + a.port
}

// knownHostMatches reports whether an OpenSSH known_hosts host field matches
// the target address. The semantics follow OpenSSH and x/crypto/ssh/knownhosts:
// comma-separated patterns, '*' and '?' wildcards, '!' negation, "[host]:port"
// for non-default ports, and hashed "|1|salt|hash" entries.
func knownHostMatches(pattern string, target knownHostAddr) bool {
	if strings.HasPrefix(pattern, "|") {
		return hashedKnownHostMatches(pattern, target)
	}

	matched := false
	for _, p := range strings.Split(pattern, ",") {
		if p == "" {
			continue
		}
		negate := false
		if strings.HasPrefix(p, "!") {
			negate = true
			p = p[1:]
		}
		if p == "" {
			continue
		}

		var a knownHostAddr
		if strings.HasPrefix(p, "[") {
			h, port, err := net.SplitHostPort(p)
			if err != nil {
				continue
			}
			a = knownHostAddr{host: h, port: port}
		} else if h, port, err := net.SplitHostPort(p); err == nil {
			a = knownHostAddr{host: h, port: port}
		} else {
			a = knownHostAddr{host: p, port: "22"}
		}

		if a.port == target.port && wildcardMatch(a.host, target.host) {
			if negate {
				return false
			}
			matched = true
		}
	}
	return matched
}

// hashedKnownHostMatches reports whether a hashed known_hosts host field
// ("|1|<base64 salt>|<base64 hash>") matches the target address. OpenSSH
// hashes the host with HMAC-SHA1, so compatibility requires HMAC-SHA1 here.
func hashedKnownHostMatches(pattern string, target knownHostAddr) bool {
	parts := strings.Split(pattern, "|")
	if len(parts) != 4 || parts[1] != "1" {
		return false
	}
	salt, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(knownhosts.Normalize(target.String())))
	return hmac.Equal(mac.Sum(nil), want)
}

// wildcardMatch matches str against pat where '*' matches any sequence of
// characters and '?' matches any single character. This is the same matching
// used by x/crypto/ssh/knownhosts.
func wildcardMatch(pat, str string) bool {
	for {
		if len(pat) == 0 {
			return len(str) == 0
		}
		if len(str) == 0 {
			return false
		}
		switch pat[0] {
		case '*':
			if len(pat) == 1 {
				return true
			}
			for i := range len(str) {
				if wildcardMatch(pat[1:], str[i:]) {
					return true
				}
			}
			return false
		case '?':
			pat = pat[1:]
			str = str[1:]
		default:
			if pat[0] != str[0] {
				return false
			}
			pat = pat[1:]
			str = str[1:]
		}
	}
}
