package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The drivers of .NET, in dotnet/. Without the SDK it is skipped.
func TestDotnet(t *testing.T) {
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
	s, db := freshTDS(t)
	tdsDo(t, db, "CREATE TABLE big (id INT PRIMARY KEY, n INT)")
	tdsDo(t, db, "CREATE TABLE Person (Id BIGINT PRIMARY KEY, Name NVARCHAR(100), Born DATETIME, Balance DECIMAL(18,2), Active BIT, Code UNIQUEIDENTIFIER, Visits INT, BossId BIGINT)")
	db.Close()
	cmd := exec.Command(sdk, filepath.Join(out, "bin", "check.dll"), strings.Replace(s.tds, ":", ",", 1))
	b, err := cmd.CombinedOutput()
	t.Logf("%s", b)
	if err != nil {
		t.Fatal(err)
	}
}
