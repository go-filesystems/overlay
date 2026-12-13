<p align="center"><img src="https://raw.githubusercontent.com/go-filesystems/brand/main/social/go-filesystems-overlay.png" alt="go-filesystems/overlay" width="720"></p>

# overlay

[![Go Reference](https://pkg.go.dev/badge/github.com/go-filesystems/overlay.svg)](https://pkg.go.dev/github.com/go-filesystems/overlay)
[![License: BSD-3-Clause](https://img.shields.io/badge/License-BSD%203--Clause-blue.svg)](https://opensource.org/licenses/BSD-3-Clause)
[![CI](https://github.com/go-filesystems/overlay/actions/workflows/ci.yml/badge.svg)](https://github.com/go-filesystems/overlay/actions/workflows/ci.yml)

Makes a **read-only filesystem writable** without rewriting it on every change —
pure Go, `CGO_ENABLED=0`, builds for every target Go builds for.

```go
o, err := overlay.New(base)          // base is any filesystem.Filesystem
defer o.Close()                      // discards unsealed changes, on purpose

o.WriteFile("/notes.txt", b, 0o644)  // lands in a spool; costs what it costs
o.DeleteFile("/old.log")             // shadowed, not moved
o.Seal(builder)                      // the container is rewritten ONCE, here
```

## Why it exists

An archive **is** a read-only filesystem: iso9660, squashfs, zip and tar all
answer reads and refuse writes, because there is nothing to mutate in place.

Offering a writable `Filesystem` over one anyway means every `WriteFile` rewrites
the whole container — **a `DeleteFile` on three gigabytes moving three gigabytes** —
and the interface then promises something cheap that is not. The caller finds out
by watching a disk.

So changes accumulate instead. A write lands in a spool directory; the container is
rewritten **once**, by `Seal`, at a moment the caller chose and named. The interface
stops lying: mutation is cheap, and the expensive thing has its own name.

## Only what changed is copied

An entry nobody touched is read from the base, and at seal time handed to the
builder **straight from the base**. An archive of three gigabytes with one small
file replaced spools that one small file.

⛔ That streaming path was unreachable for a while, and nothing noticed. `Seal`
asserted an *anonymous* interface for "can this hand out a file handle" —
structurally identical to `filesystem.Opener`, and therefore satisfied by nothing,
because Go interface satisfaction is by method set against a **named** type. Every
seal read whole files into memory and the result was correct every time. What found
it was a test that asked the base **which handles it had been asked for** and got
back an empty list.

## `Seal` takes a `Builder`, and the size is part of it

```go
type Builder interface {
	AddDir(name string, perm os.FileMode) error
	AddFile(name string, perm os.FileMode, size int64, r io.Reader) error
}
```

The size is **given rather than discovered** because tar cannot be written without
it: an entry's length goes in its header, *before* its bytes. A builder handed only
a reader would have to spool the whole entry to learn how long it is — copying a
1.2 GiB video to a temporary file to count it, when the caller knew the answer —
which is the cost this whole layer exists to avoid. A format that does not need the
size ignores it.

`r` delivers exactly `size` bytes. A builder may rely on that; a caller that breaks
it produces an archive whose header disagrees with its data, which is the one
failure every reader reports as corruption.

Entries arrive in **path order, directories before what is inside them**, so a
builder that must create a parent before its children can rely on that rather than
sorting for itself.

Implementations in the family: `iso9660.Builder`, `sevenzip`'s writer, and the tar,
zip, ar, cpio and rar builders in
[`go-filesystems/unarchive`](https://github.com/go-filesystems/unarchive).

## Close discards, Seal commits

Unsealed changes live in the spool and nowhere else. `Close` throws them away, **on
purpose and loudly**:

- a `Close` that sealed in passing would commit a rewrite nobody asked for;
- a `Close` that silently kept the spool would leave gigabytes in a temporary
  directory for the next reboot to collect.

`WithSpool(dir)` puts the working copies somewhere the caller owns, and `Close`
then leaves that directory alone.

## Untrusted base, bounded spool

The base is an archive or an image somebody handed over, so `Seal` does not trust
its directory listings. `WithLimits(overlay.Limits{...})` sets the bounds; a bound
that is hit returns an error wrapping `ErrTooLarge`, before the memory is spent:

| Bound | Default | Why |
| --- | --- | --- |
| entries `Seal` walks in the base (`MaxEntries`) | 4 Mi | every entry is held in memory (about 200 bytes) until the seal ends |
| directory nesting (`MaxDepth`) | 2048 | `PATH_MAX` (4096) holds at most 2048 one-letter components |
| live working copies in the spool (`MaxSpool`) | unlimited | set it to cap the disk a writer can take |

A base that lists a directory inside itself (hard-linked directories in a
crafted image) used to make `Seal` recurse and grow without end: it had not
returned after 200 s. `.` and `..` in a listing are not entries and are skipped;
an empty name or a name containing `/` is refused. `WriteFile` used to leave the
copy it replaced in the spool, and `DeleteFile` / `DeleteDir` the copy of what
they deleted: 100 rewrites of one 1 MiB file held 100 MiB until `Close`. They
are now released, and the bytes counted equal the live copies (`FuzzSpoolAccounting`
checks that; `FuzzSealBase` drives `Seal` over hostile listings).

## What the upper layer does not do

| | |
|---|---|
| symbolic links | `ReadLink` asks the base; nothing in the upper layer makes links |
| in-place mutation of the base | never — the base is read, and only read |
| `Rename` of a directory | refused with `ErrIsDirectory`: moving one would re-root everything the base holds beneath it |
| symlinks, owners, mtimes in `Seal` | the sealed entries carry name, mode and bytes only |

## Deleting and renaming

`Rename` is one critical section: a file with a working copy moves its spool
entry (no bytes are copied), a file still in the base is read once and written,
and a path renamed onto itself does nothing, as rename(2) says (it used to
delete the file). `DeleteDir` deletes the directory with everything beneath it,
changed children included, and answers `ErrNotFound` for a path that is not
there and `ErrNotDirectory` for a file; `DeleteFile` answers `ErrIsDirectory`
for a directory. A directory made again where one was deleted is opaque, as in
overlayfs: it starts empty and the deleted content does not come back, in reads,
listings or the sealed archive. `WriteFile` over a directory is `ErrIsDirectory`.

## Licence

BSD-3-Clause.
