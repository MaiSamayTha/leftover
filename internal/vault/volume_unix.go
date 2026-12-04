//go:build !windows

package vault

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func device(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}

// sameVolume reports whether a rename between a and b can work without copying.
func sameVolume(a, b string) bool {
	da, err1 := device(a)
	db, err2 := device(b)
	return err1 == nil && err2 == nil && da == db
}

// mountPoint walks up from path until the device changes.
func mountPoint(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dev, err := device(path)
	if err != nil {
		return "", err
	}
	for {
		parent := filepath.Dir(path)
		if parent == path {
			return path, nil
		}
		pd, err := device(parent)
		if err != nil || pd != dev {
			return path, nil
		}
		path = parent
	}
}

func isVolumeRoot(path string) bool {
	mp, err := mountPoint(path)
	return err == nil && filepath.Clean(mp) == filepath.Clean(path)
}

// makeDirWritable gives the owner full access to a folder so its contents
// can be listed and removed.
func makeDirWritable(path string) {
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		os.Chmod(path, info.Mode().Perm()|0o700)
	}
}

// isReparsePoint is a Windows idea; links on other systems show up in the
// entry's type.
func isReparsePoint(fs.DirEntry) bool { return false }

// entrySize is the disk space a file takes, measured the way a scan
// measures it (allocated blocks), so progress adds up to the sizes shown.
// It costs a stat, which is small next to the delete itself.
func entrySize(e fs.DirEntry) int64 {
	if !e.Type().IsRegular() {
		return 0
	}
	info, err := e.Info()
	if err != nil {
		return 0
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return info.Size()
}

// retry runs a delete once. Unix deletes don't fail for a moment and then
// work, so there's nothing to wait out.
func retry(f func() error) error { return f() }
