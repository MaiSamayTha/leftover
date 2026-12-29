//go:build windows

package scan

import (
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var getFileInformationByHandleEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

// Windows directory entries don't expose the link count. Open nonempty files
// for metadata only, sharing with writers and never following reparse points.
// If a file vanishes or can't be opened, keep the directory listing's size.
func fileStat(dir string, info fs.FileInfo) (dev, ino uint64, links uint64, onDisk int64) {
	links, onDisk = 1, info.Size()
	if onDisk == 0 || !info.Mode().IsRegular() {
		return
	}
	name, err := syscall.UTF16PtrFromString(metadataPath(filepath.Join(dir, info.Name())))
	if err != nil {
		return
	}
	const share = syscall.FILE_SHARE_READ | syscall.FILE_SHARE_WRITE | syscall.FILE_SHARE_DELETE
	h, err := syscall.CreateFile(name, 0, share, nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return
	}
	defer syscall.CloseHandle(h)
	var data syscall.ByHandleFileInformation
	if syscall.GetFileInformationByHandle(h, &data) != nil || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return
	}
	dev = uint64(data.VolumeSerialNumber)
	ino = uint64(data.FileIndexHigh)<<32 | uint64(data.FileIndexLow)
	links = uint64(data.NumberOfLinks)

	const (
		sparse     = 0x0200 // FILE_ATTRIBUTE_SPARSE_FILE
		compressed = 0x0800 // FILE_ATTRIBUTE_COMPRESSED
	)
	if data.FileAttributes&(sparse|compressed) != 0 {
		// Query the same handle so a replacement symlink can't redirect us.
		const fileCompressionInfo = 8
		var c struct {
			size int64
			_    [8]byte // compression format, shifts and reserved bytes
		}
		ok, _, _ := getFileInformationByHandleEx.Call(uintptr(h), fileCompressionInfo, uintptr(unsafe.Pointer(&c)), unsafe.Sizeof(c))
		if ok != 0 {
			onDisk = c.size
		}
	}
	return
}

// Direct Win32 calls don't get os.Open's long-path handling.
func metadataPath(path string) string {
	if !filepath.IsAbs(path) {
		full, err := filepath.Abs(path)
		if err != nil {
			return path
		}
		path = full
	}
	if len(path) < syscall.MAX_PATH || strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}

func deviceOf(info fs.FileInfo) uint64 { return 0 }
