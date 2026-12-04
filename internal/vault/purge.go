package vault

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Emptying an entry happens in two steps. First its manifest is marked
// Emptying, which is instant: the entry leaves the list and can no longer
// be restored. Then a background purge deletes its files, many at a time.
// A purge that's cut short (Leftover quit, the machine slept, a file was
// in use) picks up where it left off the next time one starts.

// Emptying means the entry was emptied and its files are being deleted.
const Emptying = "emptying"

// Purge is how deleting emptied entries is going.
type Purge struct {
	// Running is true while files are being deleted.
	Running bool `json:"running"`
	// Entries and Bytes are what's still waiting to be deleted.
	Entries int   `json:"entries"`
	Bytes   int64 `json:"bytes"`
	// Freed is how much has been deleted since this round of emptying
	// began, out of Total emptied in that time.
	Freed int64 `json:"freed"`
	Total int64 `json:"total"`
	// Error is why the last purge couldn't delete everything. Those
	// entries stay waiting and are tried again by the next purge.
	Error string `json:"error,omitempty"`
}

type purger struct {
	mu      sync.Mutex
	running bool
	again   bool
	pending map[string]Entry // by folder
	freed   int64            // from finished passes
	total   int64            // size of everything emptied this round
	cur     *remover
	err     error
}

// active counts purges running in this process, for Wait.
var active sync.WaitGroup

// Wait blocks until every purge in this process has finished, or ctx ends.
// Leftover calls it before exiting so emptied items are really gone.
func Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Status reports how deleting emptied entries is going.
func (v *Vault) Status() Purge {
	p := &v.purge
	p.mu.Lock()
	defer p.mu.Unlock()
	st := Purge{Running: p.running, Entries: len(p.pending), Freed: p.freed, Total: p.total}
	for _, e := range p.pending {
		st.Bytes += e.Bytes
	}
	if p.cur != nil {
		st.Freed += p.cur.freed.Load()
	}
	if p.err != nil {
		st.Error = p.err.Error()
	}
	return st
}

// Waiting reports what earlier emptying left to delete, read from disk, so
// it includes what another Leftover process emptied.
func (v *Vault) Waiting() (entries int, bytes int64) {
	for _, w := range v.waiting() {
		entries++
		bytes += w.entry.Bytes
	}
	return entries, bytes
}

// Resume starts deleting anything an earlier purge didn't finish.
func (v *Vault) Resume() { v.kick() }

// kick starts a purge, or tells the running one to look again.
func (v *Vault) kick() {
	p := &v.purge
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		p.again = true
		return
	}
	p.running, p.again, p.err = true, false, nil
	if len(p.pending) == 0 {
		p.freed, p.total = 0, 0
	}
	active.Add(1)
	go v.runPurge()
}

// mark turns an entry into one waiting to be deleted. The caller holds v.mu.
func (v *Vault) mark(e *Entry) error {
	if e.dir == "" || !v.isVaultDir(filepath.Dir(e.dir)) {
		return errors.New("refusing to empty an entry that isn't inside a vault")
	}
	if e.State != Emptying {
		e.State = Emptying
		if err := writeManifest(*e); err != nil {
			return err
		}
		v.log("empty", *e)
	}
	p := &v.purge
	p.mu.Lock()
	p.add(*e)
	p.mu.Unlock()
	return nil
}

// add records an entry as waiting to be deleted. The caller holds p.mu.
func (p *purger) add(e Entry) {
	if p.pending == nil {
		p.pending = map[string]Entry{}
	}
	if _, ok := p.pending[e.dir]; !ok {
		p.total += e.Bytes
	}
	p.pending[e.dir] = e
}

func (v *Vault) runPurge() {
	defer active.Done()
	p := &v.purge
	failed := map[string]bool{} // folders that already failed this round
	for {
		var todo []waiting
		for _, w := range v.waiting() {
			if !failed[w.dir] {
				todo = append(todo, w)
			}
		}
		if len(todo) == 0 {
			p.mu.Lock()
			if p.again {
				p.again = false
				p.mu.Unlock()
				continue
			}
			p.running, p.cur = false, nil
			p.mu.Unlock()
			return
		}

		r := newRemover()
		p.mu.Lock()
		for _, w := range todo {
			p.add(w.entry)
		}
		p.cur = r
		p.mu.Unlock()

		for _, w := range todo {
			w := w
			finish := func(err error) {
				if err == nil {
					err = removeEntryDir(w.dir)
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if err != nil {
					failed[w.dir] = true
					p.err = err
					return
				}
				delete(p.pending, w.dir)
			}
			if w.orphan {
				r.add(w.dir, finish)
			} else {
				// The items go first and the manifest last, so a purge
				// that stops part way still leaves a record to finish from.
				r.add(filepath.Join(w.dir, "items"), finish)
			}
		}
		r.run(workers())

		p.mu.Lock()
		p.freed += r.freed.Load()
		p.cur = nil
		p.mu.Unlock()
	}
}

// removeEntryDir removes what's left of an entry once its items are gone:
// the manifest and the folder.
func removeEntryDir(dir string) error {
	return removeTree(dir)
}

// waiting is a folder in a vault whose files should be deleted.
type waiting struct {
	dir    string
	entry  Entry
	orphan bool
}

// orphanAge is how old a manifest-less entry folder must be before it's
// treated as left over from an interrupted delete, rather than one that is
// being filled right now.
const orphanAge = 24 * time.Hour

// waiting lists every entry marked Emptying, and every entry folder that
// lost its manifest. Older versions of Leftover deleted entries in no
// particular order, so one cut short could lose its manifest first and
// then sit in the vault, invisible, holding space.
func (v *Vault) waiting() []waiting {
	var out []waiting
	now := v.now()
	for _, root := range v.roots() {
		dirs, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, d := range dirs {
			if !d.IsDir() || !walkable(d.Type()) {
				continue
			}
			dir := filepath.Join(root, d.Name())
			e, err := readManifest(dir)
			if err == nil {
				if e.State == Emptying {
					out = append(out, waiting{dir: dir, entry: e})
				}
				continue
			}
			created, ok := idTime(d.Name())
			if !ok || now.Sub(created) < orphanAge {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, "entry.json")); errors.Is(err, fs.ErrNotExist) {
				out = append(out, waiting{dir: dir, entry: Entry{ID: d.Name(), dir: dir}, orphan: true})
			}
		}
	}
	return out
}

// idTime reads the time from an entry ID like 20260102-150405-a1b2c3.
func idTime(id string) (time.Time, bool) {
	if len(id) != len("20060102-150405-")+6 {
		return time.Time{}, false
	}
	for _, c := range id[16:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return time.Time{}, false
		}
	}
	t, err := time.Parse("20060102-150405", id[:15])
	return t, err == nil && id[15] == '-'
}
