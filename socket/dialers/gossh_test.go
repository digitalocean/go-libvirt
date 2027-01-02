package dialers

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type testHostKeys struct {
	ecdsa   ssh.Signer
	rsa     ssh.Signer
	ed25519 ssh.Signer
}

func generateTestHostKeys(t *testing.T) testHostKeys {
	t.Helper()

	ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	ecdsaSigner, err := ssh.NewSignerFromKey(ecdsaKey)
	if err != nil {
		t.Fatalf("ecdsa signer: %v", err)
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	rsaSigner, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		t.Fatalf("rsa signer: %v", err)
	}

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	edSigner, err := ssh.NewSignerFromKey(edKey)
	if err != nil {
		t.Fatalf("ed25519 signer: %v", err)
	}

	return testHostKeys{
		ecdsa:   ecdsaSigner,
		rsa:     rsaSigner,
		ed25519: edSigner,
	}
}

func startTestSSHServer(t *testing.T, signers ...ssh.Signer) (host, port string) {
	t.Helper()

	cfg := &ssh.ServerConfig{NoClientAuth: true}
	for _, s := range signers {
		cfg.AddHostKey(s)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
	})

	go func() {
		for {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleTestSSHConn(rawConn, cfg)
		}
	}()

	h, p, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split listen addr: %v", err)
	}
	return h, p
}

func handleTestSSHConn(rawConn net.Conn, cfg *ssh.ServerConfig) {
	sshConn, chans, reqs, err := ssh.NewServerConn(rawConn, cfg)
	if err != nil {
		_ = rawConn.Close()
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(reqs)

	for newCh := range chans {
		if newCh.ChannelType() != "direct-streamlocal@openssh.com" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unexpected channel type")
			continue
		}
		ch, in, err := newCh.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(in)
		buf := make([]byte, 1)
		_, _ = ch.Read(buf)
		_ = ch.Close()
		return
	}
}

func signHostCert(t *testing.T, hostSigner, caSigner ssh.Signer, principal string) ssh.Signer {
	t.Helper()

	cert := &ssh.Certificate{
		Key:             hostSigner.PublicKey(),
		Serial:          1,
		CertType:        ssh.HostCert,
		KeyId:           "test-host-cert",
		ValidPrincipals: []string{principal},
		ValidAfter:      uint64(time.Now().Add(-time.Hour).Unix()),
		ValidBefore:     uint64(time.Now().Add(time.Hour).Unix()),
	}
	if err := cert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatalf("sign host cert: %v", err)
	}
	certSigner, err := ssh.NewCertSigner(cert, hostSigner)
	if err != nil {
		t.Fatalf("new cert signer: %v", err)
	}
	return certSigner
}

func writeKnownHosts(t *testing.T, lines []string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "known_hosts")
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return path
}

type expectedHostKeyErr int

const (
	errNone expectedHostKeyErr = iota
	errKeyUnknown
	errKeyMismatch
	errNotExist
)

func assertHostKeyError(t *testing.T, err error, want expectedHostKeyErr) {
	t.Helper()

	switch want {
	case errNone:
		if err != nil {
			t.Fatalf("unexpected dial error: %v", err)
		}
	case errKeyUnknown:
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) || len(keyErr.Want) != 0 {
			t.Fatalf("expected unknown-host *knownhosts.KeyError, got %T: %v", err, err)
		}
	case errKeyMismatch:
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
			t.Fatalf("expected key-mismatch *knownhosts.KeyError, got %T: %v", err, err)
		}
	case errNotExist:
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected fs.ErrNotExist, got %v", err)
		}
	}
}

func firstPlainHostKeyAlgo(algos []string) string {
	for _, algo := range algos {
		if !isCertAlgo(algo) {
			return algo
		}
	}
	return ""
}

func TestSSHHostKeys(t *testing.T) {
	serverKeys := generateTestHostKeys(t)
	otherKeys := generateTestHostKeys(t)

	_, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	caSigner, err := ssh.NewSignerFromKey(caKey)
	if err != nil {
		t.Fatalf("ca signer: %v", err)
	}

	t.Run("order", func(t *testing.T) {
		host, port := startTestSSHServer(t, serverKeys.ecdsa, serverKeys.rsa, serverKeys.ed25519)
		addr := net.JoinHostPort(host, port)
		hashedAddr := knownhosts.HashHostname(knownhosts.Normalize(addr))

		line := func(target string, pub ssh.PublicKey) string {
			return knownhosts.Line([]string{target}, pub)
		}
		hashedLine := func(pub ssh.PublicKey) string {
			return fmt.Sprintf("%s %s", hashedAddr, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))))
		}

		tests := []struct {
			name           string
			knownHosts     []string
			missingFile    bool
			extraOpts      []SSHOption
			wantErr        expectedHostKeyErr
			expectAppended bool
		}{
			{
				name:       "only ed25519 saved",
				knownHosts: []string{line(addr, serverKeys.ed25519.PublicKey())},
			},
			{
				name:       "only ecdsa saved",
				knownHosts: []string{line(addr, serverKeys.ecdsa.PublicKey())},
			},
			{
				name:       "only rsa saved",
				knownHosts: []string{line(addr, serverKeys.rsa.PublicKey())},
			},
			{
				name: "two saved: ed25519 and rsa",
				knownHosts: []string{
					line(addr, serverKeys.ed25519.PublicKey()),
					line(addr, serverKeys.rsa.PublicKey()),
				},
			},
			{
				name: "two saved: rsa and ed25519",
				knownHosts: []string{
					line(addr, serverKeys.rsa.PublicKey()),
					line(addr, serverKeys.ed25519.PublicKey()),
				},
			},
			{
				name: "current ecdsa before outdated rsa",
				knownHosts: []string{
					line(addr, serverKeys.ecdsa.PublicKey()),
					line(addr, otherKeys.rsa.PublicKey()),
				},
			},
			{
				name: "outdated rsa before current ecdsa",
				knownHosts: []string{
					line(addr, otherKeys.rsa.PublicKey()),
					line(addr, serverKeys.ecdsa.PublicKey()),
				},
			},
			{
				name: "another host key in file before target ed25519",
				knownHosts: []string{
					line("other.example.com:22", otherKeys.ecdsa.PublicKey()),
					line(addr, serverKeys.ed25519.PublicKey()),
				},
			},
			{
				name:       "hashed hostname with non-default port and ed25519",
				knownHosts: []string{hashedLine(serverKeys.ed25519.PublicKey())},
			},
			{
				name:       "no saved key rejects unknown host",
				knownHosts: []string{line("other.example.com:22", otherKeys.ed25519.PublicKey())},
				wantErr:    errKeyUnknown,
			},
			{
				name:           "no saved key with WithAcceptUnknownHostKey appends key",
				knownHosts:     []string{line("other.example.com:22", otherKeys.ed25519.PublicKey())},
				extraOpts:      []SSHOption{WithAcceptUnknownHostKey()},
				expectAppended: true,
			},
			{
				name:        "missing known_hosts file fails without accept unknown",
				missingFile: true,
				wantErr:     errNotExist,
			},
			{
				name:           "missing known_hosts file with WithAcceptUnknownHostKey creates file",
				missingFile:    true,
				extraOpts:      []SSHOption{WithAcceptUnknownHostKey()},
				expectAppended: true,
			},
			{
				name:       "WithInsecureIgnoreHostKey ignores mismatched key",
				knownHosts: []string{line(addr, otherKeys.ed25519.PublicKey())},
				extraOpts:  []SSHOption{WithInsecureIgnoreHostKey()},
			},
			{
				name:       "wrong saved ed25519 key fails with mismatch",
				knownHosts: []string{line(addr, otherKeys.ed25519.PublicKey())},
				wantErr:    errKeyMismatch,
			},
		}

		wantAppendedLine := line(addr, serverKeys.ecdsa.PublicKey())

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var khPath string
				if tc.missingFile {
					khPath = filepath.Join(t.TempDir(), "missing_known_hosts")
				} else {
					khPath = writeKnownHosts(t, tc.knownHosts)
				}

				opts := []SSHOption{
					UseSSHPort(port),
					UseKnownHostsFile(khPath),
					WithSSHAuthMethods(&SSHAuthMethods{}),
				}
				opts = append(opts, tc.extraOpts...)

				conn, err := NewSSH(host, opts...).Dial()
				assertHostKeyError(t, err, tc.wantErr)
				if conn != nil {
					_ = conn.Close()
				}
				if tc.expectAppended {
					data, err := os.ReadFile(khPath)
					if err != nil {
						t.Fatalf("read known_hosts: %v", err)
					}
					if !strings.Contains(string(data), wantAppendedLine) {
						t.Fatalf("expected %q in known_hosts, got:\n%s", wantAppendedLine, string(data))
					}
				}
			})
		}
	})

	t.Run("cert authority", func(t *testing.T) {
		// Host cert is ECDSA signed by an ED25519 CA so certificate algorithms must
		// remain ahead of plain key algorithms.
		hostCertSigner := signHostCert(t, serverKeys.ecdsa, caSigner, "127.0.0.1")
		host, port := startTestSSHServer(t, hostCertSigner, serverKeys.ed25519, serverKeys.rsa)
		addr := net.JoinHostPort(host, port)

		caLine := fmt.Sprintf("@cert-authority %s %s", knownhosts.Normalize(addr), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey()))))
		khPath := writeKnownHosts(t, []string{caLine})

		conn, err := NewSSH(
			host,
			UseSSHPort(port),
			UseKnownHostsFile(khPath),
			WithSSHAuthMethods(&SSHAuthMethods{}),
		).Dial()
		if err != nil {
			t.Fatalf("unexpected dial error: %v", err)
		}
		_ = conn.Close()
	})

	t.Run("default port", func(t *testing.T) {
		khPath := writeKnownHosts(t, []string{
			knownhosts.Line([]string{"example.com"}, serverKeys.ed25519.PublicKey()),
			knownhosts.Line([]string{"example.com:2222"}, serverKeys.rsa.PublicKey()),
		})

		sDefault := NewSSH("example.com", UseKnownHostsFile(khPath), WithSSHAuthMethods(&SSHAuthMethods{}))
		cfgDefault, err := sDefault.config()
		if err != nil {
			t.Fatalf("config default port: %v", err)
		}
		if got := firstPlainHostKeyAlgo(cfgDefault.HostKeyAlgorithms); got != ssh.KeyAlgoED25519 {
			t.Fatalf("default port expected first plain algorithm %q, got %q (all: %v)", ssh.KeyAlgoED25519, got, cfgDefault.HostKeyAlgorithms)
		}

		sAlt := NewSSH("example.com", UseSSHPort("2222"), UseKnownHostsFile(khPath), WithSSHAuthMethods(&SSHAuthMethods{}))
		cfgAlt, err := sAlt.config()
		if err != nil {
			t.Fatalf("config alt port: %v", err)
		}
		if got := firstPlainHostKeyAlgo(cfgAlt.HostKeyAlgorithms); got != ssh.KeyAlgoRSASHA256 {
			t.Fatalf("port 2222 expected first plain algorithm %q, got %q (all: %v)", ssh.KeyAlgoRSASHA256, got, cfgAlt.HostKeyAlgorithms)
		}
	})

	t.Run("rsa sha2 only server", func(t *testing.T) {
		rsaAlgSigner, ok := serverKeys.rsa.(ssh.AlgorithmSigner)
		if !ok {
			t.Fatalf("rsa signer does not implement ssh.AlgorithmSigner")
		}
		rsaSHA2Only, err := ssh.NewSignerWithAlgorithms(rsaAlgSigner, []string{ssh.KeyAlgoRSASHA256})
		if err != nil {
			t.Fatalf("restrict rsa signer algorithms: %v", err)
		}

		host, port := startTestSSHServer(t, serverKeys.ecdsa, rsaSHA2Only, serverKeys.ed25519)
		addr := net.JoinHostPort(host, port)
		khPath := writeKnownHosts(t, []string{
			knownhosts.Line([]string{addr}, serverKeys.rsa.PublicKey()),
		})

		conn, err := NewSSH(
			host,
			UseSSHPort(port),
			UseKnownHostsFile(khPath),
			WithSSHAuthMethods(&SSHAuthMethods{}),
		).Dial()
		if err != nil {
			t.Fatalf("unexpected dial error: %v", err)
		}
		_ = conn.Close()
	})
}
