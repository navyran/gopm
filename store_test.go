package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestStoreAtomicSaveReplacementAndFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "programs.yml")
	if err := atomicSave(path, []byte("old configuration\n")); err != nil {
		t.Fatal(err)
	}
	if err := atomicSave(path, []byte("new configuration\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new configuration\n" {
		t.Fatalf("replacement contents: %q", data)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Windows permission bits do not represent POSIX owner/group access modes.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("configuration permissions: %o", info.Mode().Perm())
	}
	// A nonempty directory forces rename failure even when running as root.
	rejected := filepath.Join(dir, "rejected")
	if err = os.Mkdir(rejected, 0700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(rejected, "programs.yml")
	old := []byte("retained configuration\n")
	if err = os.WriteFile(oldPath, old, 0600); err != nil {
		t.Fatal(err)
	}
	if err = atomicSave(rejected, []byte("must not replace")); err == nil {
		t.Fatal("rename over nonempty directory unexpectedly succeeded")
	}
	data, err = os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, old) {
		t.Fatalf("failed replacement changed existing contents: %q", data)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".gopm-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("failed atomic save leaked temporary files: %v", matches)
	}
}

func TestStoreSaveFailureDoesNotPublishProgram(t *testing.T) {
	s, _ := regressionServer(t)
	original := Program{Name: "preserved", Command: "never-executed-placeholder", StartRetries: 2}
	if err := s.addOrUpdateProgram(original); err != nil {
		t.Fatal(err)
	}
	oldProcess, _ := s.getProcess(original.Name)
	oldBytes, err := os.ReadFile(s.programPath())
	if err != nil {
		t.Fatal(err)
	}
	oldDir := s.ConfigDir
	blocked := filepath.Join(t.TempDir(), "regular-file")
	if err = os.WriteFile(blocked, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	s.ConfigDir = blocked
	replacement := original
	replacement.StartRetries = 9
	if err = s.addOrUpdateProgram(replacement); err == nil {
		t.Fatal("save through regular-file parent unexpectedly succeeded")
	}
	if err = s.addOrUpdateProgram(Program{Name: "not-published", Command: "never-executed-placeholder"}); err == nil {
		t.Fatal("new program save unexpectedly succeeded")
	}
	s.ConfigDir = oldDir
	if got := s.programs(); len(got) != 1 || !reflect.DeepEqual(got[0], original) {
		t.Fatalf("failed save published configuration: %#v", got)
	}
	if got, _ := s.getProcess(original.Name); got != oldProcess {
		t.Fatal("failed save replaced existing process")
	}
	after, err := os.ReadFile(s.programPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, oldBytes) {
		t.Fatalf("failed save changed previous file: %q", after)
	}
}

func TestStoreReadConfPreservesExistingBytesAndMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	original := []byte("# preserve comments and unknown keys\nserver:\n  addr: ':22334'\n  name: isolated\nunknown_setting: retained\n")
	if err := os.WriteFile(path, original, 0640); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(1234567890, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := readConf(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Addr != ":22334" || c.Server.Name != "isolated" {
		t.Fatalf("configuration not read: %+v", c.Server)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, original) || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() || !os.SameFile(before, after) {
		t.Fatal("readConf rewrote existing configuration")
	}
}

func TestStoreReadConfInvalidExistingFileIsNotRewritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.yml")
	original := []byte("server: [unterminated\n")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readConf(path); err == nil {
		t.Fatal("invalid YAML accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatal("readConf overwrote invalid user configuration")
	}
}
