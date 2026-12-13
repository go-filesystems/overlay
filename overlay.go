// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

// Package overlay makes a read-only filesystem writable without rewriting it
// on every change.
//
// # The problem it solves
//
// An archive is a read-only filesystem: iso9660, squashfs, zip and tar all
// answer reads and refuse writes, because there is nothing to mutate in place.
// Offering a writable Filesystem over one anyway means every WriteFile rewrites
// the whole container -- a DeleteFile on three gigabytes moving three gigabytes
// -- and the interface then promises something cheap that is not. The caller
// finds out by watching a disk.
//
// So changes are accumulated instead. A write lands in a spool directory and
// costs what that write costs; the container is rewritten ONCE, by [Overlay.Seal],
// at a moment the caller chose and named. The interface stops lying: mutation is
// cheap, and the expensive thing has its own name.
//
// # What is copied
//
// Only what changed. An entry nobody touched is read from the base and, at seal
// time, handed to the builder straight from the base -- so an archive of three
// gigabytes with one small file replaced spools that one small file.
//
// # Losing changes
//
// Unsealed changes live in the spool and nowhere else. [Overlay.Close] discards
// them, on purpose and loudly: a Close that sealed in passing would commit a
// rewrite nobody asked for, and a Close that silently kept a spool would leave
// gigabytes in a temporary directory for the next reboot to collect. Seal is the
// commit.
package overlay

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync"

	filesystem "github.com/go-filesystems/interface"
)

// Errors this package returns.
var (
	// ErrNotFound is returned for a path that is in neither layer, or that a
	// deletion has shadowed.
	ErrNotFound = errors.New("overlay: path not found")
	// ErrNotDirectory is returned when a directory operation names a file.
	ErrNotDirectory = errors.New("overlay: not a directory")
	// ErrIsDirectory is returned when a file operation names a directory.
	ErrIsDirectory = errors.New("overlay: is a directory")
	// ErrClosed is returned once the overlay has been closed.
	ErrClosed = errors.New("overlay: closed")
	// ErrExists is returned by MkDir for a path already taken.
	ErrExists = errors.New("overlay: already exists")
	// ErrTooLarge is returned, wrapped with the figure that was exceeded, when a
	// bound of [Limits] is hit: a base that lists more entries or nests deeper
	// than the limits allow, or a write that would take the spool past
	// MaxSpool. The work stops before the memory or disk is spent.
	ErrTooLarge = errors.New("overlay: limit exceeded")
)

// Defaults of [Limits].
const (
	// DefaultMaxEntries is the most entries Seal walks in the base. Every entry
	// is held in memory (about 200 bytes) until the seal ends, and a base that
	// lists a directory inside itself yields entries without end.
	DefaultMaxEntries = 4 << 20
	// DefaultMaxDepth is the deepest directory nesting Seal descends: PATH_MAX
	// (4096 on Linux) holds at most 2048 one-letter components.
	DefaultMaxDepth = 2048
)

// Limits bounds what an Overlay spends on its base and its spool. A zero field
// takes its default, except MaxSpool, where zero means unlimited.
type Limits struct {
	// MaxEntries bounds the entries Seal walks in the base. Default
	// DefaultMaxEntries.
	MaxEntries int
	// MaxDepth bounds the directory nesting Seal descends. Default
	// DefaultMaxDepth.
	MaxDepth int
	// MaxSpool bounds the bytes of live working copies in the spool; a write
	// that would exceed it fails with ErrTooLarge before touching the disk. Zero
	// is unlimited: the spool is as large as the changes the caller makes.
	MaxSpool int64
}

// WithLimits sets the bounds. See [Limits].
func WithLimits(l Limits) Option {
	return func(o *Overlay) { o.lim = l }
}

// kind is what the upper layer remembers about a path.
type kind int

const (
	// kindFile: the body is in the spool.
	kindFile kind = iota
	// kindDir: a directory the caller made.
	kindDir
	// kindGone: a tombstone. It has to be recorded rather than simply removed,
	// because the base still has the entry and would go on answering for it --
	// a deletion that forgets to shadow is a deletion that does nothing.
	kindGone
)

type change struct {
	kind  kind
	spool string // file in the spool holding the body, for kindFile
	mode  os.FileMode
	size  int64
	// opaque marks a directory made where a deletion stood: the base below it
	// stays hidden (overlayfs's "opaque" directory), or the deleted content
	// would come back the moment the name is reused.
	opaque bool
}

// Overlay is a read-only filesystem plus the changes made to it.
type Overlay struct {
	mu      sync.RWMutex
	base    filesystem.Filesystem
	spool   string
	changes map[string]*change
	// below counts, for each directory path, the live (not deleted) changes
	// beneath it, so "a directory exists because something sits in it" is a map
	// lookup and not a walk of every change.
	below    map[string]int
	seq      int
	closed   bool
	ownSpool bool

	lim        Limits
	spoolBytes int64 // bytes of live working copies
}

// Option configures an Overlay.
type Option func(*Overlay)

// WithSpool puts the working copies in dir instead of a temporary directory.
// The caller then owns it: Close leaves it alone.
func WithSpool(dir string) Option {
	return func(o *Overlay) { o.spool, o.ownSpool = dir, false }
}

// New wraps base. Nothing is read from it until something asks.
func New(base filesystem.Filesystem, opts ...Option) (*Overlay, error) {
	if base == nil {
		return nil, errors.New("overlay: no base filesystem")
	}
	o := &Overlay{base: base, changes: map[string]*change{}, below: map[string]int{}}
	for _, opt := range opts {
		opt(o)
	}
	if o.lim.MaxEntries == 0 {
		o.lim.MaxEntries = DefaultMaxEntries
	}
	if o.lim.MaxDepth == 0 {
		o.lim.MaxDepth = DefaultMaxDepth
	}
	if o.spool == "" {
		dir, err := os.MkdirTemp("", "overlay-spool-")
		if err != nil {
			return nil, err
		}
		o.spool, o.ownSpool = dir, true
	}
	return o, nil
}

// Spool is where working copies are kept, so a caller can say how much room the
// changes are taking.
func (o *Overlay) Spool() string { return o.spool }

// clean is the one spelling of a path this package uses.
func clean(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	p = path.Clean("/" + p)[1:]
	return p
}

// lookup answers what the overlay knows about p: the change if there is one,
// and whether a deletion shadows it.
func (o *Overlay) lookup(p string) (*change, bool) {
	if c, ok := o.changes[p]; ok {
		return c, c.kind == kindGone
	}
	// A deleted directory shadows everything beneath it, or a delete would have
	// to walk the base to find what it hides -- and the base may be large.
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if c, ok := o.changes[d]; ok && hides(c) {
			return nil, true
		}
	}
	return nil, false
}

// hides says whether the change c, standing at a directory's path, keeps the
// base's children below it from showing: a tombstone, an opaque directory, or a
// file (which has no children at all).
func hides(c *change) bool {
	return c.kind == kindGone || c.kind == kindFile || (c.kind == kindDir && c.opaque)
}

// entryIsDir answers what the merged view holds at cp: whether it is a
// directory, or ErrNotFound. A directory that exists only because a changed
// entry sits beneath it counts.
func (o *Overlay) entryIsDir(cp string) (bool, error) {
	c, gone := o.lookup(cp)
	if gone {
		// A tombstone at cp itself is final. Below a hiding ancestor (a deleted or
		// remade directory) the base is shadowed, but a change written since still
		// makes cp a directory.
		if c == nil && o.below[cp] > 0 {
			return true, nil
		}
		return false, ErrNotFound
	}
	if c != nil {
		return c.kind == kindDir, nil
	}
	if st, err := o.base.Stat(cp); err == nil {
		return st.Mode()&0o170000 == 0o040000, nil
	}
	if o.below[cp] > 0 {
		return true, nil
	}
	return false, ErrNotFound
}

// put records the change c at p, keeping below in step.
func (o *Overlay) put(p string, c *change) {
	o.unlive(p)
	o.changes[p] = c
	if c.kind != kindGone {
		for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
			o.below[d]++
		}
	}
}

// unlive takes p's current change out of the below counts.
func (o *Overlay) unlive(p string) {
	old, ok := o.changes[p]
	if !ok || old.kind == kindGone {
		return
	}
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if o.below[d]--; o.below[d] <= 0 {
			delete(o.below, d)
		}
	}
}

// dropBelow forgets every change under directory cp, freeing its working
// copies: a deleted directory takes its changed children with it.
func (o *Overlay) dropBelow(cp string) {
	for p, c := range o.changes {
		if strings.HasPrefix(p, cp+"/") {
			o.release(c)
			o.unlive(p)
			delete(o.changes, p)
		}
	}
}

func (o *Overlay) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	o.closed = true
	var err error
	if o.ownSpool {
		err = os.RemoveAll(o.spool)
	}
	if cerr := o.base.Close(); err == nil {
		err = cerr
	}
	return err
}

// Stat answers from the upper layer first.
func (o *Overlay) Stat(p string) (filesystem.Stat, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	cp := clean(p)
	c, gone := o.lookup(cp)
	if gone {
		return nil, ErrNotFound
	}
	if c != nil {
		return filesystem.NewStat(posixMode(c.mode, c.kind == kindDir), uint64(c.size), 0), nil
	}
	return o.base.Stat(cp)
}

// posixMode is the st_mode a Stat carries: the type in the top bits, which is
// where a uint16 keeps it and os.FileMode does not.
func posixMode(m os.FileMode, dir bool) uint16 {
	perm := uint16(m.Perm())
	if dir {
		if perm == 0 {
			perm = 0o755
		}
		return 0o040000 | perm
	}
	if perm == 0 {
		perm = 0o644
	}
	return 0o100000 | perm
}

// ReadFile reads the working copy when there is one, and the base otherwise.
func (o *Overlay) ReadFile(p string) ([]byte, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	cp := clean(p)
	c, gone := o.lookup(cp)
	if gone {
		return nil, ErrNotFound
	}
	if c != nil {
		if c.kind == kindDir {
			return nil, ErrIsDirectory
		}
		return os.ReadFile(c.spool)
	}
	return o.base.ReadFile(cp)
}

// WriteFile is the cheap operation this package exists for: it writes to the
// spool, and the container is untouched until Seal.
func (o *Overlay) WriteFile(p string, data []byte, perm os.FileMode) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	cp := clean(p)
	if cp == "" || cp == "." {
		return errors.New("overlay: a file with no name")
	}
	return o.writeLocked(cp, data, perm)
}

// checkParents refuses a write below an ancestor that cannot hold it: a deleted
// one (ErrNotFound) or a file (ErrNotDirectory). Directories that do not exist
// yet are fine; writing creates them. Letting either in left a live child under
// a tombstone or a file, which a later MkDir of that path then discarded.
func (o *Overlay) checkParents(cp string) error {
	for d := path.Dir(cp); d != "." && d != "/"; d = path.Dir(d) {
		if c, ok := o.changes[d]; ok && c.kind == kindGone {
			return ErrNotFound
		}
		if isDir, err := o.entryIsDir(d); err == nil && !isDir {
			return ErrNotDirectory
		}
	}
	return nil
}

// writeLocked is WriteFile with the lock held and the path cleaned.
func (o *Overlay) writeLocked(cp string, data []byte, perm os.FileMode) error {
	if err := o.checkParents(cp); err != nil {
		return err
	}
	// A file cannot take the place of a directory that is there: that is
	// open(2) with O_WRONLY on a directory.
	if isDir, err := o.entryIsDir(cp); err == nil && isDir {
		return ErrIsDirectory
	}
	// A rewrite replaces the working copy it finds: count only the difference.
	live := o.spoolBytes + int64(len(data))
	if old, ok := o.changes[cp]; ok && old.kind == kindFile {
		live -= old.size
	}
	if o.lim.MaxSpool > 0 && live > o.lim.MaxSpool {
		return fmt.Errorf("%w: spool would hold %d bytes, more than %d", ErrTooLarge, live, o.lim.MaxSpool)
	}
	o.seq++
	name := path.Join(o.spool, "e"+itoa(o.seq))
	if err := os.WriteFile(name, data, 0o600); err != nil {
		return err
	}
	if perm == 0 {
		perm = 0o644
	}
	o.release(o.changes[cp])
	o.put(cp, &change{kind: kindFile, spool: name, mode: perm, size: int64(len(data))})
	o.spoolBytes += int64(len(data))
	return nil
}

// release frees the working copy c holds, if any. Every WriteFile used to leave
// the copy it replaced in the spool, and a delete left the copy of the file it
// deleted: 100 rewrites of one 1 MiB file held 100 MiB until Close.
func (o *Overlay) release(c *change) {
	if c == nil || c.kind != kindFile {
		return
	}
	os.Remove(c.spool)
	o.spoolBytes -= c.size
}

// MkDir records a directory. Nothing is created in the base, which has no idea
// this happened until Seal.
func (o *Overlay) MkDir(p string, perm os.FileMode) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	cp := clean(p)
	if cp == "" || cp == "." {
		return errors.New("overlay: a directory with no name")
	}
	// mkdir(2): a parent that is deleted is ENOENT, one that is a file ENOTDIR.
	if err := o.checkParents(cp); err != nil {
		return err
	}
	c, gone := o.lookup(cp)
	if !gone && c != nil {
		return ErrExists
	} else if !gone && c == nil {
		if _, err := o.base.Stat(cp); err == nil {
			return ErrExists
		}
	}
	// A directory that exists only through the changes beneath it exists.
	if c == nil && o.below[cp] > 0 {
		return ErrExists
	}
	if perm == 0 {
		perm = 0o755
	}
	// A directory made where a deletion stood starts empty: it hides the base
	// below it, and any change left under the old one.
	if gone {
		o.dropBelow(cp)
	}
	o.release(o.changes[cp])
	o.put(cp, &change{kind: kindDir, mode: perm, opaque: gone})
	return nil
}

// DeleteFile shadows a path. The base keeps it; the overlay stops answering for
// it, and Seal leaves it out.
func (o *Overlay) DeleteFile(p string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	cp := clean(p)
	if cp == "" || cp == "." {
		return errors.New("overlay: a file with no name")
	}
	isDir, err := o.entryIsDir(cp)
	if err != nil {
		return ErrNotFound // entryIsDir's only error
	}
	if isDir {
		return ErrIsDirectory
	}
	o.release(o.changes[cp])
	o.put(cp, &change{kind: kindGone})
	return nil
}

// DeleteDir shadows a directory and everything under it.
func (o *Overlay) DeleteDir(p string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	cp := clean(p)
	if cp == "" || cp == "." {
		return errors.New("overlay: a directory with no name")
	}
	isDir, err := o.entryIsDir(cp)
	if err != nil {
		return err
	}
	if !isDir {
		return ErrNotDirectory
	}
	// The directory goes with everything changed beneath it, which would
	// otherwise stay visible: lookup answers from the changes first.
	o.dropBelow(cp)
	o.release(o.changes[cp])
	o.put(cp, &change{kind: kindGone})
	return nil
}

// Rename moves a file, under one write lock: no writer can land between the
// read and the delete and be lost. A file with a working copy moves its
// spool entry (no bytes are copied); a file still in the base is read once and
// written. Renaming a path onto itself does nothing, as rename(2) says. A
// directory is refused with ErrIsDirectory: moving one would mean re-rooting
// everything the base holds beneath it.
func (o *Overlay) Rename(from, to string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return ErrClosed
	}
	cf, ct := clean(from), clean(to)
	if cf == "" || ct == "" {
		return errors.New("overlay: a file with no name")
	}
	isDir, err := o.entryIsDir(cf)
	if err != nil {
		return err
	}
	if isDir {
		return ErrIsDirectory
	}
	if cf == ct {
		return nil
	}
	if d, err := o.entryIsDir(ct); err == nil && d {
		return ErrIsDirectory
	}
	// cf is a file, so a path inside it is refused here as ErrNotDirectory.
	if err := o.checkParents(ct); err != nil {
		return err
	}
	if c := o.changes[cf]; c != nil && c.kind == kindFile {
		o.release(o.changes[ct])
		o.put(ct, c)
		o.put(cf, &change{kind: kindGone})
		return nil
	}
	st, err := o.base.Stat(cf)
	if err != nil {
		return ErrNotFound
	}
	data, err := o.base.ReadFile(cf)
	if err != nil {
		return err
	}
	perm := os.FileMode(st.Mode() & 0o777)
	if err := o.writeLocked(ct, data, perm); err != nil {
		return err
	}
	o.put(cf, &change{kind: kindGone})
	return nil
}

// ReadLink asks the base: nothing in the upper layer makes links.
func (o *Overlay) ReadLink(p string) (string, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	cp := clean(p)
	if _, gone := o.lookup(cp); gone {
		return "", ErrNotFound
	}
	if _, ok := o.changes[cp]; ok {
		return "", errors.New("overlay: not a symbolic link")
	}
	return o.base.ReadLink(cp)
}

// ListDir merges the two layers: what the base holds, minus what is shadowed,
// plus what was added.
func (o *Overlay) ListDir(dir string) ([]filesystem.DirEntry, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	cd := clean(dir)
	if _, gone := o.lookup(cd); gone {
		return nil, ErrNotFound
	}

	// A file lists nothing; an opaque directory lists only what was made in it.
	hiddenBase := false
	if c := o.changes[cd]; c != nil {
		if c.kind == kindFile {
			return nil, ErrNotDirectory
		}
		hiddenBase = c.opaque
	}
	kinds := map[string]bool{} // name -> is a directory
	if hiddenBase {
		// the base is not asked
	} else if entries, err := o.base.ListDir(cd); err == nil {
		for _, e := range entries {
			kinds[e.Name()] = e.FileType() == fileTypeDir
		}
	} else if len(o.changes) == 0 {
		// Nothing added here and the base says no: its answer is the answer.
		return nil, err
	}
	// What the upper layer adds or takes away in this directory.
	for p, c := range o.changes {
		if path.Dir("/"+p) != "/"+cd && !(cd == "" && !strings.Contains(p, "/")) {
			continue
		}
		name := path.Base(p)
		switch c.kind {
		case kindGone:
			delete(kinds, name)
		case kindDir:
			kinds[name] = true
		default:
			kinds[name] = false
		}
	}
	names := make([]string, 0, len(kinds))
	for n := range kinds {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]filesystem.DirEntry, 0, len(names))
	for i, n := range names {
		var ft uint8
		if kinds[n] {
			ft = fileTypeDir
		}
		out = append(out, filesystem.NewDirEntry(uint64(i+1), n, ft))
	}
	return out, nil
}

// fileTypeDir is the directory marker this org's DirEntry carries.
const fileTypeDir = 2

// OpenFile hands out a handle. A working copy is opened from the spool; an
// untouched entry is asked of the base, if the base offers handles at all.
func (o *Overlay) OpenFile(p string) (filesystem.File, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	cp := clean(p)
	c, gone := o.lookup(cp)
	if gone {
		return nil, ErrNotFound
	}
	if c != nil {
		if c.kind == kindDir {
			return nil, ErrIsDirectory
		}
		f, err := os.Open(c.spool)
		if err != nil {
			return nil, err
		}
		return &spoolFile{f: f, size: c.size}, nil
	}
	op, ok := o.base.(filesystem.Opener)
	if !ok {
		return nil, errors.New("overlay: the base hands out no file handles")
	}
	return op.OpenFile(cp)
}

// spoolFile is a working copy, which is an ordinary file and so answers ReadAt
// without any of the cost an archive entry carries.
type spoolFile struct {
	f    *os.File
	size int64
}

func (s *spoolFile) ReadAt(p []byte, off int64) (int, error) { return s.f.ReadAt(p, off) }
func (s *spoolFile) Size() int64                             { return s.size }
func (s *spoolFile) Close() error                            { return s.f.Close() }

// itoa keeps the spool names short without pulling in strconv for one call.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

var _ filesystem.Filesystem = (*Overlay)(nil)
var _ filesystem.Opener = (*Overlay)(nil)
var _ io.Closer = (*Overlay)(nil)
