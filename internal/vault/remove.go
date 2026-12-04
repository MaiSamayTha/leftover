package vault

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
)

// remover deletes folder trees using several workers at once. Deleting a
// file is mostly waiting on the disk and, on Windows, on antivirus checks,
// so running many deletes side by side is several times faster than
// os.RemoveAll, which deletes one file after another.
//
// It never follows links: a symlink or junction is removed itself, and
// what it points to is left alone.
type remover struct {
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []job // used as a stack, so the walk goes deep first and stays small
	active int   // jobs being worked on

	// freed counts the bytes of files removed so far.
	freed atomic.Int64
	// failed counts files and folders that couldn't be removed.
	failed atomic.Int64

	errMu    sync.Mutex
	firstErr error
}

// node is a folder being emptied. It is removed once every job under it
// has finished.
type node struct {
	path    string
	parent  *node
	pending atomic.Int32
	done    func(error) // only set on roots

	permOnce sync.Once
}

// job is either a folder to list (files == nil) or a batch of its entries
// to delete.
type job struct {
	n     *node
	files []fs.DirEntry
}

// batchSize is how many files one job deletes. Big folders (Cargo's deps,
// say) are split up so several workers share them.
const batchSize = 128

func newRemover() *remover {
	r := &remover{}
	r.cond = sync.NewCond(&r.mu)
	return r
}

// workers is how many deletes run at once.
func workers() int {
	n := 4 * runtime.NumCPU()
	if n < 8 {
		n = 8
	}
	if n > 48 {
		n = 48
	}
	return n
}

// removeTree deletes path and everything under it, and returns the first
// error it hit. It keeps going after errors, so as much as possible is gone.
func removeTree(path string) error {
	r := newRemover()
	var err error
	r.add(path, func(e error) { err = e })
	r.run(workers())
	return err
}

// add queues a tree. done is called with nil once the tree is gone, or
// with the reason it isn't.
func (r *remover) add(path string, done func(error)) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		done(nil)
		return
	}
	if err != nil {
		r.fail(path, err)
		done(r.reason(err))
		return
	}
	if !info.IsDir() || !walkable(info.Mode()) {
		if err := r.removeOne(path); err != nil {
			done(r.reason(err))
			return
		}
		done(nil)
		return
	}
	n := &node{path: path, done: done}
	r.push(job{n: n})
}

// run works through the queue with the given number of workers and
// returns when everything queued has been handled.
func (r *remover) run(workers int) {
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				j, ok := r.pop()
				if !ok {
					return
				}
				if j.files == nil {
					r.list(j.n)
				} else {
					r.removeFiles(j.n, j.files)
				}
				r.finishJob()
			}
		}()
	}
	wg.Wait()
}

func (r *remover) push(j job) {
	r.mu.Lock()
	r.queue = append(r.queue, j)
	r.mu.Unlock()
	r.cond.Signal()
}

// pop waits for a job. It reports false once the queue is empty and no
// running job can add more.
func (r *remover) pop() (job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.queue) == 0 {
		if r.active == 0 {
			return job{}, false
		}
		r.cond.Wait()
	}
	j := r.queue[len(r.queue)-1]
	r.queue[len(r.queue)-1] = job{}
	r.queue = r.queue[:len(r.queue)-1]
	r.active++
	return j, true
}

func (r *remover) finishJob() {
	r.mu.Lock()
	r.active--
	idle := r.active == 0 && len(r.queue) == 0
	r.mu.Unlock()
	if idle {
		r.cond.Broadcast()
	} else {
		r.cond.Signal()
	}
}

// list reads a folder and queues its contents: each subfolder as its own
// job, files in batches.
func (r *remover) list(n *node) {
	entries, err := os.ReadDir(n.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && isPermission(err) {
		r.unlock(n)
		entries, err = os.ReadDir(n.path)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			r.fail(n.path, err)
		}
		r.finishNode(n)
		return
	}
	var dirs []*node
	var files []fs.DirEntry
	for _, e := range entries {
		if e.IsDir() && walkable(e.Type()) && !isReparsePoint(e) {
			dirs = append(dirs, &node{path: filepath.Join(n.path, e.Name()), parent: n})
		} else {
			files = append(files, e)
		}
	}
	batches := (len(files) + batchSize - 1) / batchSize
	total := len(dirs) + batches
	if total == 0 {
		r.finishNode(n)
		return
	}
	n.pending.Store(int32(total))
	for _, d := range dirs {
		r.push(job{n: d})
	}
	for i := 0; i < len(files); i += batchSize {
		end := min(i+batchSize, len(files))
		r.push(job{n: n, files: files[i:end]})
	}
}

func (r *remover) removeFiles(n *node, files []fs.DirEntry) {
	for _, e := range files {
		p := filepath.Join(n.path, e.Name())
		size := entrySize(e)
		err := r.removeEntry(n, p)
		if err == nil {
			r.freed.Add(size)
		}
	}
	r.childDone(n)
}

// removeEntry removes one file or link inside n, making n writable first
// if that's what stops it.
func (r *remover) removeEntry(n *node, p string) error {
	err := removeLeaf(p)
	if err != nil && isPermission(err) {
		r.unlock(n)
		err = removeLeaf(p)
	}
	if err != nil {
		r.fail(p, err)
	}
	return err
}

func (r *remover) removeOne(p string) error {
	err := removeLeaf(p)
	if err != nil {
		r.fail(p, err)
	}
	return err
}

// unlock gives the owner full access to a folder, once, so its contents
// can be listed and removed. Some tools (the Go module cache, for one)
// make their folders read-only.
func (r *remover) unlock(n *node) {
	n.permOnce.Do(func() { makeDirWritable(n.path) })
}

func (r *remover) childDone(n *node) {
	if n.pending.Add(-1) == 0 {
		r.finishNode(n)
	}
}

// finishNode removes an emptied folder and tells its parent.
func (r *remover) finishNode(n *node) {
	for n != nil {
		err := removeDir(n.path)
		if err != nil && isPermission(err) {
			if n.parent != nil {
				r.unlock(n.parent)
			}
			makeDirWritable(n.path) // a read-only folder attribute on Windows
			err = removeDir(n.path)
		}
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err != nil && r.failed.Load() == 0 {
			// Nothing inside failed, so this folder itself is the problem.
			r.fail(n.path, err)
		}
		if n.done != nil {
			if err != nil {
				err = r.reason(err)
			}
			n.done(err)
		}
		if n.parent == nil || n.parent.pending.Add(-1) != 0 {
			return
		}
		n = n.parent
	}
}

func (r *remover) fail(path string, err error) {
	r.failed.Add(1)
	r.errMu.Lock()
	if r.firstErr == nil {
		r.firstErr = fmt.Errorf("couldn't delete %s: %w", path, friendly(err))
	}
	r.errMu.Unlock()
}

// reason is the error to report for a tree that wasn't fully removed: the
// first thing that went wrong, which explains more than "folder not empty".
func (r *remover) reason(fallback error) error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	if r.firstErr != nil {
		return r.firstErr
	}
	return fallback
}

// walkable reports whether a folder's mode means it can be walked into:
// links and other special entries are removed, never followed.
func walkable(m fs.FileMode) bool {
	return m&(fs.ModeSymlink|fs.ModeIrregular|fs.ModeDevice|fs.ModeNamedPipe|fs.ModeSocket) == 0
}

func isPermission(err error) bool { return errors.Is(err, fs.ErrPermission) }

// osRemove is os.Remove, kept in a variable so tests can make a delete fail.
var osRemove = os.Remove

// removeLeaf removes a file or link, treating "already gone" as done.
func removeLeaf(p string) error {
	err := retry(func() error { return osRemove(p) })
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// removeDir removes an empty folder, treating "already gone" as done.
func removeDir(p string) error {
	err := retry(func() error { return osRemove(p) })
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
