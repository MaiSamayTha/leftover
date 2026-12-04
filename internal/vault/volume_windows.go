//go:build windows

package vault

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func sameVolume(a, b string) bool {
	va, vb := filepath.VolumeName(a), filepath.VolumeName(b)
	return va != "" && strings.EqualFold(va, vb)
}

func mountPoint(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.VolumeName(path) + `\`, nil
}

func isVolumeRoot(path string) bool {
	clean := filepath.Clean(path)
	return clean == filepath.VolumeName(clean)+`\` || clean == filepath.VolumeName(clean)
}

// makeDirWritable clears a folder's read-only attribute, which stops
// Windows from removing it.
func makeDirWritable(path string) {
	os.Chmod(path, 0o777)
}

// isReparsePoint reports a junction, symlink or other reparse point, which
// is removed itself and never walked into. Go already reports most of
// these as links or irregular files; this catches the rest.
func isReparsePoint(e fs.DirEntry) bool {
	info, err := e.Info()
	if err != nil {
		return true // can't tell, so don't walk in
	}
	d, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && d.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// entrySize is a file's size, for progress, measured the way a scan
// measures it on Windows. The folder listing already has it, so this
// costs nothing.
func entrySize(e fs.DirEntry) int64 {
	if !e.Type().IsRegular() {
		return 0
	}
	info, err := e.Info()
	if err != nil {
		return 0
	}
	return info.Size()
}

const (
	errorSharingViolation = syscall.Errno(32)
	errorLockViolation    = syscall.Errno(33)
	errorDirNotEmpty      = syscall.Errno(145)
)

// retry runs a delete, and tries again for a moment when Windows says a
// file is in use or a folder isn't empty yet. Both are usually brief: an
// antivirus scan or the search indexer holding a file, or a delete that
// hasn't finished on a drive without POSIX delete semantics (FAT, exFAT,
// network shares, older Windows). "Access denied" isn't retried: it means
// a read-only folder, which the caller fixes, or a program that's running
// from inside the folder, which waiting won't fix.
func retry(f func() error) error {
	wait := 10 * time.Millisecond
	for i := 0; ; i++ {
		err := f()
		if err == nil || i == 5 || !transient(err) {
			return err
		}
		time.Sleep(wait)
		wait *= 2
	}
}

func transient(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case errorSharingViolation, errorLockViolation, errorDirNotEmpty:
		return true
	}
	return false
}
