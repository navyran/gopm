package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDailyLogRollover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	clock := time.Now().In(time.Local)
	out := newDailyLog(path)
	out.now = func() time.Time { return clock }
	defer out.Close()
	for _, text := range []string{"first\n", "second\n"} {
		if _, err := io.WriteString(out, text); err != nil {
			t.Fatal(err)
		}
	}
	clock = clock.AddDate(0, 0, 1)
	if _, err := io.WriteString(out, "next day\n"); err != nil {
		t.Fatal(err)
	}
	assertLogContents(t, path, "next day\n")
	archives, err := filepath.Glob(filepath.Join(filepath.Dir(path), "output-*.log"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives: %v, error: %v", archives, err)
	}
	assertLogContents(t, archives[0], "first\nsecond\n")
}

func TestDailyLogRestart(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(map[bool]string{false: "same day", true: "previous day"}[old], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "output.log")
			if err := os.WriteFile(path, []byte("existing\n"), 0644); err != nil {
				t.Fatal(err)
			}
			clock := time.Now().In(time.Local)
			mtime := clock
			if old {
				mtime = clock.AddDate(0, 0, -1)
			}
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			out := newDailyLog(path)
			out.now = func() time.Time { return clock }
			defer out.Close()
			if _, err := io.WriteString(out, "new\n"); err != nil {
				t.Fatal(err)
			}
			want := "existing\nnew\n"
			if old {
				want = "new\n"
			}
			assertLogContents(t, path, want)
		})
	}
}

func TestDailyLogConcurrentWritesAndClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	out := newDailyLog(path)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, err := io.WriteString(out, "line\n"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	assertLogContents(t, path, strings.Repeat("line\n", 800))
	if _, err := io.WriteString(out, "late\n"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("write after close: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDailyLogRotationFailure(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(parent, []byte("retained"), 0644); err != nil {
		t.Fatal(err)
	}
	out := newDailyLog(filepath.Join(parent, "output.log"))
	defer out.Close()
	out.day = "2000-01-01"
	if n, err := io.WriteString(out, "must fail\n"); err == nil || n != 0 {
		t.Fatalf("write returned %d, %v", n, err)
	}
	if out.day != "2000-01-01" {
		t.Fatal("failed rotation advanced the day")
	}
}

func assertLogContents(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Fatalf("%s: got %q, want %q", path, data, want)
	}
}
