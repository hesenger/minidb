package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
)

// The program that an update starts from: an earlier commit. None of before the change of format can be
// updated, so there is none until the commit that is the base of the new one.
const olderCommit = ""

var (
	building sync.Mutex
	isCommit = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// buildOlder makes the program of an earlier commit, once for this machine, and says where it is.
func buildOlder(repository, commit string) (string, error) {
	if commit == "" {
		return "", errors.New("there is no earlier version to update from: the format changed with no way from the one before")
	}
	if !isCommit.MatchString(commit) {
		return "", fmt.Errorf("%q is not a commit", commit)
	}
	building.Lock()
	defer building.Unlock()
	folder := filepath.Join(os.TempDir(), "firecrest-older")
	out := filepath.Join(folder, commit)
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	source, err := os.MkdirTemp(folder, "source")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(source)
	for _, args := range [][]string{
		{"git", "-C", repository, "archive", "--output", filepath.Join(source, "all.tar"), commit},
		{"tar", "-xf", filepath.Join(source, "all.tar"), "-C", source},
		{"blood", "build", "-o", "firecrest", "--release"},
	} {
		cmd := exec.Command(args[0], args[1:]...)
		if args[0] == "blood" {
			cmd.Dir = source
		}
		if said, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("the program of %s: %s: %w\n%s", commit, args[0], err, said)
		}
	}
	// Whoever finds it there finds all of it.
	return out, os.Rename(filepath.Join(source, "firecrest"), out)
}
