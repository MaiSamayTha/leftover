package vault

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// tree makes dirs folders of files files each, spread over a few levels.
func tree(t testing.TB, root string, dirs, files int) {
	t.Helper()
	for d := 0; d < dirs; d++ {
		dir := filepath.Join(root, fmt.Sprintf("pkg%d", d%37), fmt.Sprintf("v%d", d), "lib")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < files; f++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.js", f)), []byte("module.exports = 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func gone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s should be gone, got %v", p, err)
	}
}

func there(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); err != nil {
		t.Fatalf("%s should still be there: %v", p, err)
	}
}

func TestRemoveTree(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "node_modules")
	tree(t, root, 60, 5)
	// One flat folder bigger than a batch, an empty folder, and a deep one.
	flat := filepath.Join(root, "deps")
	os.MkdirAll(flat, 0o755)
	for i := 0; i < batchSize*3+7; i++ {
		os.WriteFile(filepath.Join(flat, fmt.Sprint(i)), nil, 0o644)
	}
	os.MkdirAll(filepath.Join(root, "empty", "inside"), 0o755)
	deep := root
	for i := 0; i < 60; i++ {
		deep = filepath.Join(deep, "d")
	}
	mk(t, filepath.Join(deep, "leaf"), "x")

	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	gone(t, root)
	there(t, base)
}

func TestRemoveTreeNeverFollowsLinks(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "precious")
	mk(t, filepath.Join(outside, "keep.txt"), "mine")
	root := filepath.Join(base, "node_modules")
	mk(t, filepath.Join(root, "a", "index.js"), "x")
	if err := os.Symlink(outside, filepath.Join(root, "a", "linked-dir")); err != nil {
		t.Skip("can't make symlinks here:", err)
	}
	os.Symlink(filepath.Join(outside, "keep.txt"), filepath.Join(root, "linked-file"))
	os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(root, "dangling"))

	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	gone(t, root)
	there(t, filepath.Join(outside, "keep.txt"))
}

func TestRemoveTreeHandlesReadOnly(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "mod")
	mk(t, filepath.Join(root, "example.com", "m@v1", "go.mod"), "module m")
	mk(t, filepath.Join(root, "example.com", "m@v1", "sub", "x.go"), "package x")
	os.Chmod(filepath.Join(root, "example.com", "m@v1", "go.mod"), 0o444)
	os.Chmod(filepath.Join(root, "example.com", "m@v1", "sub"), 0o555)
	os.Chmod(filepath.Join(root, "example.com", "m@v1"), 0o555)
	if runtime.GOOS != "windows" {
		// No read permission at all: the folder has to be opened up to list it.
		mk(t, filepath.Join(root, "locked", "secret"), "x")
		os.Chmod(filepath.Join(root, "locked"), 0o000)
	}
	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	gone(t, root)
}

func TestRemoveTreeKeepsGoingAndSaysWhy(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "target")
	tree(t, root, 20, 4)
	stuck := filepath.Join(root, "pkg3", "v3", "lib", "f2.js")
	defer func(f func(string) error) { osRemove = f }(osRemove)
	osRemove = func(p string) error {
		if p == stuck {
			return &fs.PathError{Op: "remove", Path: p, Err: fs.ErrPermission}
		}
		return os.Remove(p)
	}
	err := removeTree(root)
	if err == nil || !strings.Contains(err.Error(), "f2.js") {
		t.Fatalf("want an error naming the stuck file, got %v", err)
	}
	// Everything else is gone; only the stuck file and its folders remain.
	there(t, stuck)
	gone(t, filepath.Join(root, "pkg3", "v3", "lib", "f1.js"))
	gone(t, filepath.Join(root, "pkg4"))
	n := 0
	filepath.Walk(root, func(p string, info fs.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			n++
		}
		return nil
	})
	if n != 1 {
		t.Fatalf("only the stuck file should be left, found %d files", n)
	}
}

func TestRemoveTreeOnFileAndMissing(t *testing.T) {
	base := t.TempDir()
	f := filepath.Join(base, "file")
	mk(t, f, "x")
	if err := removeTree(f); err != nil {
		t.Fatal(err)
	}
	gone(t, f)
	if err := removeTree(filepath.Join(base, "missing")); err != nil {
		t.Fatalf("a missing folder is already removed: %v", err)
	}
}

// BenchmarkRemove compares this package's remover with os.RemoveAll on a
// node_modules-sized tree. LEFTOVER_BENCH_FILES sets the number of files.
//
//	go test ./internal/vault -run '^$' -bench Remove -benchtime 3x
func BenchmarkRemove(b *testing.B) {
	files := 20000
	if s := os.Getenv("LEFTOVER_BENCH_FILES"); s != "" {
		fmt.Sscan(s, &files)
	}
	for _, c := range []struct {
		name string
		rm   func(string) error
	}{{"os.RemoveAll", os.RemoveAll}, {"removeTree", removeTree}} {
		b.Run(c.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				root := filepath.Join(b.TempDir(), "node_modules")
				tree(b, root, files/10, 10)
				b.StartTimer()
				start := time.Now()
				if err := c.rm(root); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(files)/time.Since(start).Seconds(), "files/s")
			}
		})
	}
}
