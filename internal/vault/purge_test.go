package vault

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitPurge(t *testing.T, v *Vault) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Wait(ctx); err != nil {
		t.Fatal("purge didn't finish:", err)
	}
}

func TestEmptyReturnsBeforeDeleting(t *testing.T) {
	v, _ := setup(t)
	nm := filepath.Join(v.Home, "app", "node_modules")
	tree(t, nm, 30, 5)
	e, err := v.Move(req(nm))
	if err != nil {
		t.Fatal(err)
	}

	// Hold the delete until we've looked at the state in between.
	release := make(chan struct{})
	defer func(f func(string) error) { osRemove = f }(osRemove)
	osRemove = func(p string) error { <-release; return os.Remove(p) }

	if _, err := v.Empty(e.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := v.List(); len(list) != 0 {
		t.Fatalf("an emptied entry shouldn't list: %+v", list)
	}
	if st := v.Status(); st.Entries != 1 || st.Bytes != e.Bytes || !st.Running {
		t.Fatalf("status should show the entry being deleted: %+v", st)
	}
	if _, _, err := v.Restore(e.ID, false); err == nil || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("an emptied entry can't be put back, got %v", err)
	}
	// Emptying it again is harmless and isn't logged twice.
	if _, err := v.Empty(e.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitPurge(t, v)

	if st := v.Status(); st.Entries != 0 || st.Running || st.Error != "" || st.Freed == 0 {
		t.Fatalf("status after the purge: %+v", st)
	}
	gone(t, filepath.Join(v.Dir, "vault", e.ID))
	events, _ := v.History(0)
	n := 0
	for _, ev := range events {
		if ev.Action == "empty" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want one empty event, got %d", n)
	}
}

func TestPurgeFailureKeepsEntryAndResumes(t *testing.T) {
	v, _ := setup(t)
	target := filepath.Join(v.Home, "rs", "target")
	tree(t, target, 10, 3)
	other := filepath.Join(v.Home, "web", "node_modules")
	tree(t, other, 10, 3)
	e, err := v.Move(req(target))
	if err != nil {
		t.Fatal(err)
	}
	e2, err := v.Move(req(other))
	if err != nil {
		t.Fatal(err)
	}

	stuck := filepath.Join(v.Dir, "vault", e.ID, "items", "0", "pkg2", "v2", "lib", "f1.js")
	defer func(f func(string) error) { osRemove = f }(osRemove)
	osRemove = func(p string) error {
		if p == stuck {
			return &fs.PathError{Op: "remove", Path: p, Err: fs.ErrPermission}
		}
		return os.Remove(p)
	}
	gone2, err := v.EmptyAll()
	if err != nil || len(gone2) != 2 {
		t.Fatalf("EmptyAll: %v %+v", err, gone2)
	}
	waitPurge(t, v)

	st := v.Status()
	if st.Entries != 1 || st.Running || !strings.Contains(st.Error, "f1.js") {
		t.Fatalf("the stuck entry should wait with a reason: %+v", st)
	}
	// The other entry went regardless, and the stuck one kept its manifest.
	gone(t, filepath.Join(v.Dir, "vault", e2.ID))
	there(t, filepath.Join(v.Dir, "vault", e.ID, "entry.json"))

	// Once the file can be deleted, a fresh Vault (a new launch) finishes the job.
	osRemove = os.Remove
	v2, err := Open(v.Dir, 14)
	if err != nil {
		t.Fatal(err)
	}
	if list, _ := v2.List(); len(list) != 0 {
		t.Fatalf("the half-deleted entry shouldn't list: %+v", list)
	}
	v2.Resume()
	waitPurge(t, v2)
	gone(t, filepath.Join(v.Dir, "vault", e.ID))
	if st := v2.Status(); st.Entries != 0 || st.Error != "" {
		t.Fatalf("status after resuming: %+v", st)
	}
}

func TestPurgeClearsOrphanedEntryFolders(t *testing.T) {
	v, _ := setup(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	v.Now = func() time.Time { return now }
	root := filepath.Join(v.Dir, "vault")

	// Left by an old version whose delete removed entry.json first.
	orphan := filepath.Join(root, "20260520-101500-a1b2c3")
	tree(t, filepath.Join(orphan, "items", "0"), 5, 3)
	// Too new to be an orphan: a Move could be filling it right now.
	fresh := filepath.Join(root, "20260601-115959-d4e5f6")
	mk(t, filepath.Join(fresh, "items", "0", "x"), "x")
	// Not an entry folder at all.
	other := filepath.Join(root, "notes")
	mk(t, filepath.Join(other, "x"), "x")
	// A manifest that won't parse isn't an orphan either.
	broken := filepath.Join(root, "20260101-000000-abcdef")
	mk(t, filepath.Join(broken, "entry.json"), "{nope")

	v.Resume()
	waitPurge(t, v)
	gone(t, orphan)
	there(t, filepath.Join(fresh, "items", "0", "x"))
	there(t, filepath.Join(other, "x"))
	there(t, filepath.Join(broken, "entry.json"))
}

func TestEmptyExpiredLeavesFreshEntries(t *testing.T) {
	v, _ := setup(t)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	v.Now = func() time.Time { return now }
	old := filepath.Join(v.Home, "old", "target")
	fresh := filepath.Join(v.Home, "fresh", "target")
	mk(t, filepath.Join(old, "bin"), "x")
	mk(t, filepath.Join(fresh, "bin"), "y")
	eOld, _ := v.Move(req(old))
	now = now.Add(20 * 24 * time.Hour)
	eFresh, _ := v.Move(req(fresh))
	if _, err := v.EmptyExpired(); err != nil {
		t.Fatal(err)
	}
	waitPurge(t, v)
	gone(t, filepath.Join(v.Dir, "vault", eOld.ID))
	there(t, filepath.Join(v.Dir, "vault", eFresh.ID, "items", "0", "bin"))
}

func TestIDTime(t *testing.T) {
	if _, ok := idTime("20260102-150405-a1b2c3"); !ok {
		t.Fatal("a real ID should parse")
	}
	for _, id := range []string{"", "notes", "20260102-150405-A1B2C3", "20260102-150405_a1b2c3", "20261302-150405-a1b2c3", "20260102-150405-a1b2c3d"} {
		if _, ok := idTime(id); ok {
			t.Fatalf("%q isn't an entry ID", id)
		}
	}
}
