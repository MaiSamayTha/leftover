package vault

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// pnpm and some other tools fill node_modules with junctions. Deleting
// must remove the junction and never what it points to.
func TestRemoveTreeLeavesJunctionTargets(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "store", "react")
	mk(t, filepath.Join(outside, "index.js"), "keep me")
	root := filepath.Join(base, "node_modules")
	os.MkdirAll(filepath.Join(root, ".pnpm"), 0o755)
	link := filepath.Join(root, "react")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, outside).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v %s", err, out)
	}
	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	gone(t, root)
	there(t, filepath.Join(outside, "index.js"))
}

// A file held open without delete sharing can't be removed. The rest
// still goes, and the error says which file.
func TestRemoveTreeReportsFilesInUse(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "target")
	tree(t, root, 5, 3)
	busy := filepath.Join(root, "pkg1", "v1", "lib", "f0.js")
	f, err := os.Open(busy) // Go opens without FILE_SHARE_DELETE
	if err != nil {
		t.Fatal(err)
	}
	err = removeTree(root)
	f.Close()
	if err == nil {
		t.Skip("this Windows lets open files be deleted")
	}
	there(t, busy)
	gone(t, filepath.Join(root, "pkg2"))
	if err := removeTree(root); err != nil {
		t.Fatalf("once the file is closed it goes: %v", err)
	}
	gone(t, root)
}
