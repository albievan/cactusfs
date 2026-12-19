package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/kms/local"
	"github.com/albievan/cactusfs/internal/adapters/nodetls"
)

func readTestFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDevInit(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "config")
	env := envMap(map[string]string{envKMSPhrase: nodePassphrase})
	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runDevInit(args, &stdout, &stderr, env)
		return code, stdout.String(), stderr.String()
	}

	code, stdout, stderr := run("--dir", dir, "--nodes", "node1,node2,node3", "--hosts", "s3.example.test,10.1.2.3")
	if code != exitOK || !strings.Contains(stdout, "3 nodes") {
		t.Fatalf("dev-init: exit %d, %q, %q", code, stdout, stderr)
	}

	// Every node can load its identity, and it names the node.
	for _, id := range []string{"node1", "node2", "node3"} {
		identity, err := nodetls.Load(filepath.Join(dir, "nodes", id+".pem"), filepath.Join(dir, "nodes", id+".key"), filepath.Join(dir, devNodeCAFile))
		if err != nil || identity.NodeID() != id {
			t.Errorf("node %s: %v", id, err)
		}
		info, err := os.Stat(filepath.Join(dir, "nodes", id+".key"))
		// Windows keeps no such bits: there a file's mode says only whether
		// it can be written, and who may read it is not in it.
		if err != nil {
			t.Errorf("key of %s: %v", id, err)
		} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("key of %s: mode %v", id, info.Mode().Perm())
		}
	}
	// The key file opens with the passphrase, and only with it.
	if _, err := local.Open(filepath.Join(dir, devKMSFile), []byte(nodePassphrase)); err != nil {
		t.Errorf("KMS key file: %v", err)
	}
	if _, err := local.Open(filepath.Join(dir, devKMSFile), []byte("another passphrase entirely")); err == nil {
		t.Error("KMS key file opened with the wrong passphrase")
	}

	// The certificate of the S3 listener is for clients: it is valid under
	// its own CA for the names clients use, and it is NOT a certificate of
	// the node CA - whatever that CA signs is a node of the cluster.
	pair, err := tls.X509KeyPair(readTestFile(t, dir, devS3CertFile), readTestFile(t, dir, devS3KeyFile))
	if err != nil {
		t.Fatalf("S3 certificate: %v", err)
	}
	pool := func(name string) *x509.CertPool {
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(readTestFile(t, dir, name)) {
			t.Fatalf("%s holds no certificate", name)
		}
		return p
	}
	for _, name := range []string{"localhost", "127.0.0.1", "node2", "s3.example.test", "10.1.2.3"} {
		if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: pool(devS3CAFile), DNSName: name}); err != nil {
			t.Errorf("S3 certificate for %s: %v", name, err)
		}
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: pool(devNodeCAFile), DNSName: "localhost"}); err == nil {
		t.Error("the S3 certificate is signed by the node CA")
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{
		Roots: pool(devS3CAFile), DNSName: "localhost", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err == nil {
		t.Error("the S3 certificate can be used as a client certificate")
	}
	// No CA key is kept: nothing in the directory can sign.
	entries, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, path := range entries {
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			continue
		}
		data := readTestFile(t, dir, filepath.Base(path))
		for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
			if strings.Contains(block.Type, "PRIVATE KEY") && filepath.Base(path) != devS3KeyFile {
				t.Errorf("%s holds a private key", path)
			}
		}
	}

	// A second run changes nothing: the key file is the only copy of the
	// cluster's key.
	before := readTestFile(t, dir, devKMSFile)
	code, stdout, _ = run("--dir", dir, "--nodes", "node1,node2,node3,node4")
	if code != exitOK || !strings.Contains(stdout, "nothing written") {
		t.Errorf("second dev-init: exit %d, %q", code, stdout)
	}
	if !bytes.Equal(readTestFile(t, dir, devKMSFile), before) {
		t.Fatal("a second dev-init replaced the KMS key file")
	}
	if _, err := os.Stat(filepath.Join(dir, "nodes", "node4.pem")); err == nil {
		t.Error("a second dev-init wrote into a complete directory")
	}

	// A directory that is neither empty nor complete is not touched.
	partial := t.TempDir()
	writeTestFile(t, filepath.Join(partial, devKMSFile), "the key of some cluster")
	code, _, stderr = run("--dir", partial, "--nodes", "node1")
	if code != exitError || !strings.Contains(stderr, "not empty and not complete") {
		t.Errorf("dev-init into a partial directory: exit %d, %q", code, stderr)
	}
	if string(readTestFile(t, partial, devKMSFile)) != "the key of some cluster" {
		t.Fatal("dev-init overwrote a file it did not write")
	}

	empty := t.TempDir()
	usage := map[string][]string{
		"no directory":     {"--nodes", "a"},
		"no nodes":         {"--dir", empty},
		"stray argument":   {"--dir", empty, "--nodes", "a", "extra"},
		"zero validity":    {"--dir", empty, "--nodes", "a", "--validity", "0"},
		"unknown flag":     {"--dir", empty, "--nodes", "a", "--overwrite"},
		"both passphrases": {"--dir", empty, "--nodes", "a", "--kms-passphrase-file", "p"},
	}
	for name, args := range usage {
		if code, _, _ := run(args...); code != exitUsage {
			t.Errorf("%s: exit %d, want %d", name, code, exitUsage)
		}
	}
	for name, args := range map[string][]string{
		"bad node ID": {"--dir", filepath.Join(empty, "a"), "--nodes", "Node_1"},
		"node twice":  {"--dir", filepath.Join(empty, "b"), "--nodes", "a,a"},
	} {
		if code, _, _ := run(args...); code != exitError {
			t.Errorf("%s: exit %d, want %d", name, code, exitError)
		}
	}
	if code, _, _ := runDevInitNoPassphrase(empty); code != exitUsage {
		t.Errorf("no passphrase: exit %d", code)
	}
	if code, stdout, _ := run("--help"); code != exitOK || stdout != "" {
		t.Errorf("--help: exit %d", code)
	}
	// Through the command line.
	var out, errOut bytes.Buffer
	if code := run2(t, &out, &errOut, env, "dev-init", "--dir", filepath.Join(empty, "c"), "--nodes", "a,b"); code != exitOK {
		t.Errorf("cactusfs dev-init: exit %d, %q", code, errOut.String())
	}
}

func runDevInitNoPassphrase(dir string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runDevInit([]string{"--dir", dir, "--nodes", "a"}, &stdout, &stderr, noEnv)
	return code, stdout.String(), stderr.String()
}

func run2(t *testing.T, stdout, stderr *bytes.Buffer, env func(string) string, args ...string) int {
	t.Helper()
	return run(t.Context(), args, stdout, stderr, env)
}

// TestDevInitHosts: the S3 certificate names what --hosts lists, or what
// CACTUSFS_TLS_HOSTS lists when the flag is not given (Goal AR, ADR-0048), so
// that a client on another machine of the LAN can verify it; the flag wins
// over the variable, a name is there once, and what is neither a DNS name nor
// an IP address is refused before anything is written.
func TestDevInitHosts(t *testing.T) {
	t.Parallel()
	always := []string{"localhost", "a"}
	alwaysIPs := []string{"127.0.0.1", "::1"}
	tests := []struct {
		name     string
		env      string
		args     []string
		code     int
		dnsNames []string
		ips      []string
		stderr   string
	}{
		{name: "neither", code: exitOK, dnsNames: always, ips: alwaysIPs},
		{
			name: "the variable", env: "s3.lan.example.test, 192.0.2.10,2001:db8::10", code: exitOK,
			dnsNames: append(slices.Clone(always), "s3.lan.example.test"), ips: append(slices.Clone(alwaysIPs), "192.0.2.10", "2001:db8::10"),
		},
		{
			name: "the flag", args: []string{"--hosts", "nas.example.test,198.51.100.4"}, code: exitOK,
			dnsNames: append(slices.Clone(always), "nas.example.test"), ips: append(slices.Clone(alwaysIPs), "198.51.100.4"),
		},
		{
			name: "the flag wins over the variable", env: "192.0.2.10", args: []string{"--hosts", "198.51.100.4"}, code: exitOK,
			dnsNames: always, ips: append(slices.Clone(alwaysIPs), "198.51.100.4"),
		},
		{
			name: "each name once", env: "S3.example.test,s3.example.test,localhost,127.0.0.1,192.0.2.10,192.0.2.10", code: exitOK,
			dnsNames: append(slices.Clone(always), "s3.example.test"), ips: append(slices.Clone(alwaysIPs), "192.0.2.10"),
		},
		{
			name: "a wildcard", env: "*.s3.example.test", code: exitOK,
			dnsNames: append(slices.Clone(always), "*.s3.example.test"), ips: alwaysIPs,
		},
		{
			name: "a wildcard over two labels", env: "*.example.test", code: exitOK,
			dnsNames: append(slices.Clone(always), "*.example.test"), ips: alwaysIPs,
		},
		{name: "a space in a name", env: "s3 example", code: exitUsage, stderr: `"s3 example" is not a DNS name`},
		{name: "a URL", args: []string{"--hosts", "https://s3.example.test"}, code: exitUsage, stderr: "is not a DNS name"},
		{name: "a label too long", env: strings.Repeat("a", 64) + ".example.test", code: exitUsage, stderr: "is not a DNS name"},
		{name: "a hyphen first", env: "-s3.example.test", code: exitUsage, stderr: "is not a DNS name"},
		{name: "an empty label", env: "s3..example.test", code: exitUsage, stderr: "is not a DNS name"},
		{name: "a wildcard alone", env: "*", code: exitUsage, stderr: "is not a DNS name"},
		{name: "a wildcard over a top-level domain", env: "*.com", code: exitUsage, stderr: "is a wildcard over a single label"},
		{name: "a wildcard over a single label", args: []string{"--hosts", "s3.example.test,*.lan"}, code: exitUsage, stderr: "is a wildcard over a single label"},
		{name: "a wildcard over nothing", env: "*.", code: exitUsage, stderr: "is not a DNS name"},
		{name: "a wildcard inside", env: "s3.*.example.test", code: exitUsage, stderr: "is not a DNS name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "config")
			env := envMap(map[string]string{envKMSPhrase: nodePassphrase, envTLSHosts: tt.env})
			var stdout, stderr bytes.Buffer
			code := runDevInit(append([]string{"--dir", dir, "--nodes", "a"}, tt.args...), &stdout, &stderr, env)
			if code != tt.code {
				t.Fatalf("exit %d, want %d: %q", code, tt.code, stderr.String())
			}
			if tt.code != exitOK {
				if !strings.Contains(stderr.String(), tt.stderr) {
					t.Errorf("stderr %q, want it to say %q", stderr.String(), tt.stderr)
				}
				if _, err := os.Stat(dir); err == nil {
					t.Errorf("a refused run made %s", dir)
				}
				return
			}
			block, _ := pem.Decode(readTestFile(t, dir, devS3CertFile))
			if block == nil {
				t.Fatal("s3.pem holds no certificate")
			}
			leaf, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(leaf.DNSNames, tt.dnsNames) {
				t.Errorf("DNS names %v, want %v", leaf.DNSNames, tt.dnsNames)
			}
			var ips []string
			for _, ip := range leaf.IPAddresses {
				ips = append(ips, ip.String())
			}
			if !slices.Equal(ips, tt.ips) {
				t.Errorf("IP addresses %v, want %v", ips, tt.ips)
			}
		})
	}
}

// FuzzValidateTLSHost: whatever is accepted as an extra name is an IP
// address or a name of at most 253 characters whose labels are DNS labels,
// the first of which may be the wildcard over at least two more.
func FuzzValidateTLSHost(f *testing.F) {
	for _, seed := range []string{"s3.example.test", "192.0.2.1", "::1", "*.example.test", "*", "*.com", "*.", "a..b", "-a", "a b", strings.Repeat("a", 64)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, host string) {
		if validateTLSHost(host) != nil {
			return
		}
		if net.ParseIP(host) != nil {
			return
		}
		if len(host) > maxDNSName {
			t.Fatalf("accepted %d characters", len(host))
		}
		labels := strings.Split(host, ".")
		if labels[0] == "*" && len(labels) < 3 {
			t.Fatalf("accepted %q, a wildcard over fewer than two labels", host)
		}
		for i, label := range labels {
			if (i > 0 || label != "*") && !dnsLabel(label) {
				t.Fatalf("accepted %q, whose label %q is no DNS label", host, label)
			}
		}
	})
}
