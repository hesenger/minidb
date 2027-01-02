package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dotnet builds dotnet/ and answers how to run it. Without the SDK the test is skipped.
func dotnet(t *testing.T) func(args ...string) (string, error) {
	t.Helper()
	sdk, err := exec.LookPath("dotnet")
	if err != nil {
		sdk = filepath.Join(os.Getenv("HOME"), ".dotnet", "dotnet")
		if _, err := os.Stat(sdk); err != nil {
			t.Skip("there is no dotnet")
		}
	}
	if v, err := exec.Command(sdk, "--version").Output(); err != nil || !strings.HasPrefix(string(v), "10.") {
		t.Skipf("it needs .NET 10, and there is %s", v)
	}
	// Outside the repo, so that nothing is built in it.
	out := t.TempDir()
	if err := os.CopyFS(out, os.DirFS("dotnet")); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command(sdk, "build", out, "-v", "q", "--nologo", "-o", filepath.Join(out, "bin")).CombinedOutput(); err != nil {
		t.Fatalf("%s", b)
	}
	return func(args ...string) (string, error) {
		cmd := exec.Command(sdk, append([]string{filepath.Join(out, "bin", "check.dll")}, args...)...)
		// On macOS .NET only has TLS 1.3 when it is told to use the library of the system that has it.
		cmd.Env = append(os.Environ(), "DOTNET_SYSTEM_NET_SECURITY_USENETWORKFRAMEWORK=1")
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
}

// The drivers of .NET, in clear and inside TLS.
func TestDotnet(t *testing.T) {
	run := dotnet(t)
	folder := t.TempDir()
	p, other := makePaper(t, folder, "item", nil, nil), makePaper(t, folder, "other", nil, nil)
	strict := "Encrypt=Strict;ServerCertificate=" + p.cert
	for _, encryption := range []string{"Encrypt=false", strict} {
		s, db := freshTDS(t, p.args()...)
		tdsDo(t, db, "CREATE TABLE big (id INT PRIMARY KEY, n INT)")
		tdsDo(t, db, "CREATE TABLE Person (Id BIGINT PRIMARY KEY, Name NVARCHAR(100), Born DATETIME, Balance DECIMAL(18,2), Active BIT, Code UNIQUEIDENTIFIER, Visits INT, BossId BIGINT)")
		db.Close()
		args := []string{strings.Replace(s.tds, "127.0.0.1:", "localhost,", 1)}
		if encryption == strict {
			args = append(args, encryption)
		}
		b, err := run(args...)
		t.Logf("%s", b)
		if err != nil {
			t.Fatal(encryption, err)
		}
	}

	s := start(t, t.TempDir(), append([]string{"--tds", "0"}, p.args("--tls-only")...)...)
	exec1(t, s, "main", "CREATE DATABASE x")
	for encryption, want := range map[string]string{
		strict: "open", "Encrypt=Strict;ServerCertificate=" + other.cert: "certificate", "Encrypt=Strict": "certificate",
		"Encrypt=Strict;TrustServerCertificate=true": "certificate", "Encrypt=false": "handshake", "Encrypt=true": "does not support encryption", "Encrypt=true;TrustServerCertificate=true": "does not support encryption",
	} {
		b, err := run(strings.Replace(s.tds, "127.0.0.1:", "localhost,", 1), encryption, "open")
		t.Logf("%s: %s", encryption, b)
		if err != nil || !strings.Contains(b, want) {
			t.Errorf("%s: %v %s", encryption, err, b)
		}
	}
}
