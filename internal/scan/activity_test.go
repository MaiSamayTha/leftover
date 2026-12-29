package scan

import (
	"compress/zlib"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectActivityUsesLastCheckout(t *testing.T) {
	dir := t.TempDir()
	id := strings.Repeat("a", 40)
	entry := id + " " + id + " A Name <a@example.org> "
	log := strings.Repeat(entry+"1500000000 -0700\tcommit: initial\n", 1000)
	log += entry + "1600000000 +0530\tcheckout: moving to main\t123 400\n"
	writeGitFile(t, dir, "logs/HEAD", log)
	writeGitFile(t, dir, "index", "recent")
	write(t, filepath.Join(dir, "package.json"), 2)

	if got := projectActivity(dir, time.Now()); got.Unix() != 1600000000 {
		t.Errorf("activity = %v, want the last checkout", got)
	}
}

func TestProjectActivityWithoutReflog(t *testing.T) {
	for _, detached := range []bool{false, true} {
		t.Run(fmt.Sprintf("detached=%t", detached), func(t *testing.T) {
			dir := t.TempDir()
			id := strings.Repeat("b", 40)
			if detached {
				writeGitFile(t, dir, "HEAD", id+"\n")
			} else {
				writeGitFile(t, dir, "HEAD", "ref: refs/heads/topic/test\n")
				writeGitFile(t, dir, "refs/heads/topic/test", id+"\n")
			}
			body := "tree " + id + "\nauthor A <a@example.org> 1500000000 +0000\n" +
				"committer B <b@example.org> 1600000000 -0400\n\nInitial commit\n"
			var object strings.Builder
			z := zlib.NewWriter(&object)
			fmt.Fprintf(z, "commit %d\x00%s", len(body), body)
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			writeGitFile(t, dir, "objects/"+id[:2]+"/"+id[2:], object.String())
			if got := projectActivity(dir, time.Now()); got.Unix() != 1600000000 {
				t.Errorf("activity = %v, want the commit time", got)
			}
		})
	}
}

func TestProjectActivityFallsBackToIndex(t *testing.T) {
	dir := t.TempDir()
	writeGitFile(t, dir, "logs/HEAD", "incomplete entry\n")
	writeGitFile(t, dir, "HEAD", "ref: refs/heads/unborn\n")
	writeGitFile(t, dir, "index", "index")
	want := time.Now().Add(time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(dir, ".git", "index"), want, want); err != nil {
		t.Fatal(err)
	}
	if got := projectActivity(dir, time.Time{}); !got.Equal(want) {
		t.Errorf("activity = %v, want index time %v", got, want)
	}
}

func TestGitActivityIgnoresLinkedLogs(t *testing.T) {
	dir := t.TempDir()
	id := strings.Repeat("c", 40)
	writeGitFile(t, dir, "other/HEAD", id+" "+id+" C <c@example.org> 1600000000 +0000\tcommit: initial\n")
	if err := os.Symlink(filepath.Join(dir, ".git", "other"), filepath.Join(dir, ".git", "logs")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := gitActivity(dir); !got.IsZero() {
		t.Errorf("unexpected activity from symlink: %v", got)
	}
}

func writeGitFile(t *testing.T, dir, name, data string) {
	t.Helper()
	p := filepath.Join(dir, ".git", name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestProjectActivityLongReflogMessage(t *testing.T) {
	id := strings.Repeat("a", 40)
	ident := id + " " + id + " A Name <a@example.org> "
	old := ident + "1500000000 +0000\tcommit: first\n"
	for _, prefix := range []string{"", old} {
		for _, length := range []int{9000, 24000} {
			dir := t.TempDir()
			writeGitFile(t, dir, "logs/HEAD", prefix+ident+"1600000000 -0400\t"+strings.Repeat("x", length)+"\n")
			if got := gitActivity(dir); got.Unix() != 1600000000 {
				t.Errorf("prefix length %d, message length %d: activity %v, want last reflog entry", len(prefix), length, got)
			}
		}
	}
}

func TestPackedRef(t *testing.T) {
	dir := t.TempDir()
	ref := "refs/heads/topic"
	id := strings.Repeat("c", 40)
	other := strings.Repeat("d", 40)
	writeGitFile(t, dir, "packed-refs", "# pack-refs with: peeled fully-peeled sorted\n"+other+" "+ref+"-old\n"+id+" "+ref+"\n")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if got := readRef(root, ref); got != id {
		t.Errorf("packed ref = %q, want %q", got, id)
	}
	writeGitFile(t, dir, ref, other+"\n")
	if got := readRef(root, ref); got != other {
		t.Errorf("loose ref = %q, want %q", got, other)
	}
}

func TestPackedRefIgnoresSymlink(t *testing.T) {
	dir := t.TempDir()
	name := "refs/heads/main"
	writeGitFile(t, dir, "other", strings.Repeat("e", 40)+" "+name+"\n")
	if err := os.Symlink("other", filepath.Join(dir, ".git", "packed-refs")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if got := readRef(root, name); got != "" {
		t.Errorf("unexpected ref from symlink: %q", got)
	}
}
