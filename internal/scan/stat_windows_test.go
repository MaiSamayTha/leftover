package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestWindowsHardLinks(t *testing.T) {
	dir := t.TempDir()
	// A package store link can be nested beyond MAX_PATH.
	path := filepath.Join(dir, strings.Repeat("nested", 24), strings.Repeat("project", 20), "data")
	const size = 64 << 10
	write(t, path, size)
	// An independent file with the same contents must still count.
	write(t, filepath.Join(dir, "b", "copy"), size)
	if err := os.Link(path, filepath.Join(dir, "b", "link")); err != nil {
		t.Fatal(err)
	}

	s := NewSizer(2)
	ctx := context.Background()
	one, err := s.Measure(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Measure(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Bytes != 2*one.Bytes || got.Logical != 3*size || got.Files != 3 {
		t.Errorf("Measure = %+v, want two files on disk and three names", got)
	}
	tree, err := s.Tree(ctx, dir, TreeOptions{Keep: 1})
	if err != nil {
		t.Fatal(err)
	}
	if tree.Bytes != 2*one.Bytes || tree.Files != 3 {
		t.Errorf("Tree = %d bytes, %d files, want %d bytes and 3 files", tree.Bytes, tree.Files, 2*one.Bytes)
	}
}

func TestWindowsRelativeMetadataPath(t *testing.T) {
	dir := t.TempDir()
	// The working directory fits in MAX_PATH but the file below it doesn't.
	work := filepath.Join(dir, strings.Repeat("d", max(1, syscall.MAX_PATH-len(dir)-16)))
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	rel := filepath.Join("cache", "package", "index.js")
	want := metadataPath(filepath.Join(work, rel))
	if !strings.HasPrefix(want, `\\?\`) {
		t.Fatalf("missing extended path prefix in %q", want)
	}
	if got := metadataPath(rel); got != want {
		t.Errorf("metadataPath(%q) = %q, want %q", rel, got, want)
	}
	if got := metadataPath(want); got != want {
		t.Errorf("already-prefixed path changed to %q", got)
	}
}

func TestWindowsDiskUsage(t *testing.T) {
	const (
		setSparse      = 0x0900c4 // FSCTL_SET_SPARSE
		setCompression = 0x09c040 // FSCTL_SET_COMPRESSION
		size           = 1 << 20
	)
	for _, tc := range []struct {
		name string
		code uint32
	}{
		{"sparse", setSparse},
		{"compressed", setCompression},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "data")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			var in *byte
			var n, returned uint32
			format := [2]byte{1, 0} // COMPRESSION_FORMAT_DEFAULT
			if tc.code == setCompression {
				in, n = &format[0], 2
				if _, err := f.Write(make([]byte, size)); err != nil {
					f.Close()
					t.Fatal(err)
				}
			}
			err = syscall.DeviceIoControl(syscall.Handle(f.Fd()), tc.code, in, n, nil, 0, &returned, nil)
			if err != nil {
				f.Close()
				if err == syscall.Errno(1) || err == syscall.Errno(50) { // invalid function or unsupported
					t.Skipf("volume does not support %s files: %v", tc.name, err)
				}
				t.Fatal(err)
			}
			if tc.code == setSparse {
				_, err = f.WriteAt([]byte{1}, size-1)
			}
			if err == nil {
				err = f.Sync()
			}
			if closeErr := f.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			s := NewSizer(1)
			ctx := context.Background()
			got, err := s.Measure(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if got.Bytes < 0 || got.Bytes >= size || got.Logical != size || got.Files != 1 {
				t.Errorf("Measure = %+v, want fewer than %d bytes on disk", got, size)
			}
			if tc.code == setSparse && got.Bytes == 0 {
				t.Error("missing the allocated part of the sparse file")
			}
			tree, err := s.Tree(ctx, dir, TreeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tree.Bytes != got.Bytes || tree.Files != 1 {
				t.Errorf("Tree = %d bytes, %d files, want %d bytes and 1 file", tree.Bytes, tree.Files, got.Bytes)
			}
		})
	}
}
