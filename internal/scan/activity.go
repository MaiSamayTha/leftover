package scan

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// HEAD's reflog records a checkout even when it points to an old commit.
// Without a reflog, try the loose commit object before falling back to mtimes.
func gitActivity(dir string) time.Time {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return time.Time{}
	}
	defer root.Close()

	if t := reflogTime(root); !t.IsZero() {
		return t
	}

	id := readRef(root, "HEAD")
	if ref, ok := strings.CutPrefix(id, "ref: "); ok && strings.HasPrefix(ref, "refs/") {
		id = readRef(root, ref)
	}
	if !gitObjectID(id) {
		return time.Time{}
	}
	f := gitFile(root, "objects/"+id[:2]+"/"+id[2:])
	if f == nil {
		return time.Time{}
	}
	defer f.Close()
	z, err := zlib.NewReader(f)
	if err != nil {
		return time.Time{}
	}
	defer z.Close()

	lines := bufio.NewScanner(io.LimitReader(z, 64<<10))
	if !lines.Scan() || !strings.HasPrefix(lines.Text(), "commit ") {
		return time.Time{}
	}
	for lines.Scan() && lines.Text() != "" {
		if strings.HasPrefix(lines.Text(), "committer ") {
			return gitTime(lines.Text())
		}
	}
	return time.Time{}
}

func gitObjectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

// Only the final entry matters, even in a long-lived checkout.
func reflogTime(root *os.Root) time.Time {
	log := gitFile(root, "logs/HEAD")
	if log == nil {
		return time.Time{}
	}
	defer log.Close()
	size, err := log.Seek(0, io.SeekEnd)
	if err != nil || size == 0 {
		return time.Time{}
	}
	// The message can span many chunks. Skip the final newline when
	// looking backwards, then read just the beginning of the last record.
	var buf [8192]byte
	start := size - 1
	for start > 0 {
		n := min(start, int64(len(buf)))
		start -= n
		if _, err := log.ReadAt(buf[:n], start); err != nil {
			return time.Time{}
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			start += int64(i) + 1
			break
		}
	}
	n, err := log.ReadAt(buf[:min(size-start, int64(len(buf)))], start)
	if err != nil {
		return time.Time{}
	}
	entry, _, _ := bytes.Cut(buf[:n], []byte{'\t'})
	old, rest, _ := strings.Cut(string(entry), " ")
	next, rest, _ := strings.Cut(rest, " ")
	if !gitObjectID(old) || !gitObjectID(next) {
		return time.Time{}
	}
	return gitTime(rest)
}

// Git identities end in an epoch timestamp and a numeric time zone.
func gitTime(ident string) time.Time {
	_, stamp, ok := strings.Cut(ident, "> ")
	fields := strings.Fields(stamp)
	if !ok || len(fields) != 2 {
		return time.Time{}
	}
	if _, err := time.Parse("-0700", fields[1]); err != nil {
		return time.Time{}
	}
	seconds, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func readRef(root *os.Root, name string) string {
	f := gitFile(root, name)
	// A loose ref overrides any older entry left by git pack-refs.
	if f == nil && strings.HasPrefix(name, "refs/") {
		return packedRef(root, name)
	}
	if f == nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func packedRef(root *os.Root, name string) string {
	packed := gitFile(root, "packed-refs")
	if packed == nil {
		return ""
	}
	defer packed.Close()
	lines := bufio.NewScanner(packed)
	for lines.Scan() {
		id, ref, ok := strings.Cut(lines.Text(), " ")
		if ok && ref == name {
			return id
		}
	}
	return ""
}

// A ref can name a nested path. As in the project walk, don't follow
// links or descend into a different file system.
func gitFile(root *os.Root, name string) *os.File {
	local, err := filepath.Localize(".git/" + name)
	if err != nil {
		return nil
	}
	info, err := root.Stat(".")
	if err != nil {
		return nil
	}
	dev := deviceOf(info)
	var path string
	for _, part := range strings.Split(local, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		info, err = root.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || deviceOf(info) != dev {
			return nil
		}
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	f, _ := root.Open(local)
	return f
}
