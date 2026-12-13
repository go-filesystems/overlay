// Copyright (c) 2026, go-filesystems
// SPDX-License-Identifier: BSD-3-Clause

package overlay

import (
	"errors"
	"sync"
	"testing"

	filesystem "github.com/go-filesystems/interface"
)

// Regression tests for the 2026-12-11 audit (issues #14 and #15).

func mustRead(t *testing.T, o *Overlay, p, want string) {
	t.Helper()
	got, err := o.ReadFile(p)
	if err != nil || string(got) != want {
		t.Fatalf("ReadFile(%q) = %q, %v; want %q", p, got, err, want)
	}
}

func mustMiss(t *testing.T, o *Overlay, p string) {
	t.Helper()
	if got, err := o.ReadFile(p); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadFile(%q) = %q, %v; want ErrNotFound", p, got, err)
	}
}

func TestRenameOntoItselfKeepsTheFile(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a.txt": "precious"})
	for _, to := range []string{"a.txt", "/./a.txt", `\a.txt`, "x/../a.txt"} {
		if err := o.Rename("a.txt", to); err != nil {
			t.Fatalf("Rename onto %q: %v", to, err)
		}
		mustRead(t, o, "a.txt", "precious")
	}
	// A working copy too: the spool must keep it.
	if err := o.WriteFile("w", []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("w", "./w"); err != nil {
		t.Fatal(err)
	}
	mustRead(t, o, "w", "body")
	if n := spoolFiles(t, o); n != 1 {
		t.Fatalf("spool holds %d files, want 1", n)
	}
	r := &recorder{}
	if err := o.Seal(r); err != nil {
		t.Fatal(err)
	}
	if r.files["a.txt"] != "precious" || r.files["w"] != "body" {
		t.Fatalf("sealed %v", r.files)
	}
}

func TestRenameOfAMissingSourceStillFails(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1"})
	if err := o.Rename("nope", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("self-rename of a missing path: %v", err)
	}
	if err := o.Rename("nope", "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename of a missing path: %v", err)
	}
}

func TestRenameMovesWithoutCopyingAWorkingCopy(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"base": "from the base"})
	if err := o.WriteFile("w", []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("w", "w2"); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, o, "w")
	mustRead(t, o, "w2", "12345")
	if n := spoolFiles(t, o); n != 1 || o.spoolBytes != 5 {
		t.Fatalf("after moving a working copy: %d spool files, %d bytes", n, o.spoolBytes)
	}
	if err := o.Rename("base", "w2"); err != nil {
		t.Fatal(err)
	}
	mustRead(t, o, "w2", "from the base")
	mustMiss(t, o, "base")
	if n := spoolFiles(t, o); n != 1 || o.spoolBytes != int64(len("from the base")) {
		t.Fatalf("after replacing: %d spool files, %d bytes", n, o.spoolBytes)
	}
}

func TestRenameRefusesDirectories(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/f": "x", "g": "y"})
	if err := o.Rename("d", "e"); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("rename of a directory: %v", err)
	}
	if err := o.Rename("g", "d"); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("rename onto a directory: %v", err)
	}
	mustRead(t, o, "d/f", "x")
	mustRead(t, o, "g", "y")
}

// Run under -race: the rename is one critical section, so a file is in exactly
// one place when the dust settles.
func TestConcurrentRenamesLoseNothing(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "payload"})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if i%2 == 0 {
					_ = o.Rename("a", "b")
				} else {
					_ = o.Rename("b", "a")
				}
			}
		}(i)
	}
	wg.Wait()
	_, ea := o.ReadFile("a")
	_, eb := o.ReadFile("b")
	if (ea == nil) == (eb == nil) {
		t.Fatalf("the file is in %s places (a: %v, b: %v)", map[bool]string{true: "no", false: "two"}[ea != nil], ea, eb)
	}
}

func TestADeletedDirectoryStaysDeletedWhenRemade(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/secret.txt": "deleted", "keep.txt": "k"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, o, "d/secret.txt")
	if es, err := o.ListDir("d"); err != nil || len(es) != 0 {
		t.Fatalf("ListDir(d) = %v, %v; want empty", es, err)
	}
	// What is made in it afterwards shows; the old content still does not.
	if err := o.WriteFile("d/new.txt", []byte("n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRead(t, o, "d/new.txt", "n")
	mustMiss(t, o, "d/secret.txt")
	r := &recorder{}
	if err := o.Seal(r); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.files["d/secret.txt"]; ok {
		t.Fatalf("the sealed archive holds the deleted file: %v", r.files)
	}
	if r.files["d/new.txt"] != "n" || r.files["keep.txt"] != "k" {
		t.Fatalf("sealed %v", r.files)
	}
}

func TestADirectoryRemadeBelowADeletedOneStaysEmpty(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/s/secret.txt": "deleted"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d/s", 0o755); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, o, "d/s/secret.txt")
	r := &recorder{}
	if err := o.Seal(r); err != nil {
		t.Fatal(err)
	}
	if len(r.files) != 0 {
		t.Fatalf("sealed %v", r.files)
	}
}

func TestAFileWrittenWhereADirectoryWasHidesItsContent(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/secret.txt": "deleted"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d", []byte("now a file"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRead(t, o, "d", "now a file")
	mustMiss(t, o, "d/secret.txt")
	if _, err := o.ListDir("d"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("ListDir of a file: %v", err)
	}
	r := &recorder{}
	if err := o.Seal(r); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.files["d/secret.txt"]; ok || r.files["d"] != "now a file" {
		t.Fatalf("sealed %v", r.files)
	}
}

func TestDeleteDirTakesTheChangedChildrenWithIt(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/old": "o"})
	if err := o.WriteFile("d/new", []byte("n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, o, "d/new")
	mustMiss(t, o, "d/old")
	if n := spoolFiles(t, o); n != 0 || o.spoolBytes != 0 {
		t.Fatalf("%d spool files, %d bytes left", n, o.spoolBytes)
	}
	if err := o.MkDir("d", 0); err != nil {
		t.Fatal(err)
	}
	mustMiss(t, o, "d/new")
}

func TestDeleteRefusesWhatIsNotThere(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"keep.txt": "k", "d/f": "x"})
	if err := o.DeleteDir("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteDir of a missing path: %v", err)
	}
	if err := o.DeleteDir("keep.txt"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("DeleteDir of a file: %v", err)
	}
	mustRead(t, o, "keep.txt", "k")
	if err := o.DeleteFile("d"); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("DeleteFile of a base directory: %v", err)
	}
	mustRead(t, o, "d/f", "x")
	if err := o.DeleteFile("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteFile of a missing path: %v", err)
	}
	if len(o.changes) != 0 {
		t.Fatalf("refused deletions left %d changes", len(o.changes))
	}
}

func TestWriteFileRefusesADirectory(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/f": "x"})
	if err := o.WriteFile("d", []byte("z"), 0o644); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("WriteFile over a base directory: %v", err)
	}
	if err := o.MkDir("m", 0); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("m", []byte("z"), 0o644); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("WriteFile over a made directory: %v", err)
	}
	if n := spoolFiles(t, o); n != 0 {
		t.Fatalf("a refused write left %d spool files", n)
	}
}

func TestAnAlreadyDeletedPathIsNotThereToDeleteAgain(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1", "d/f": "x"})
	if err := o.DeleteFile("a"); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteFile("a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteFile: %v", err)
	}
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteDir("d"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteDir: %v", err)
	}
	if err := o.Rename("a", "z"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename of a deleted file: %v", err)
	}
}

func TestNamelessPathsAreRefusedByName(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1"})
	for _, p := range []string{"", ".", "/", "x/.."} {
		for what, err := range map[string]error{
			"DeleteDir":   o.DeleteDir(p),
			"DeleteFile":  o.DeleteFile(p),
			"Rename from": o.Rename(p, "z"),
			"Rename to":   o.Rename("a", p),
		} {
			if err == nil || errors.Is(err, ErrNotFound) {
				t.Fatalf("%s(%q): want the no-name refusal, got %v", what, p, err)
			}
		}
	}
	mustRead(t, o, "a", "1")
	if len(o.changes) != 0 {
		t.Fatalf("refusals left %d changes", len(o.changes))
	}
}

func TestRenameAfterCloseIsClosed(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1"})
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("a", "b"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Rename after Close: %v", err)
	}
}

func TestAWorkingCopyCannotBeRenamedOntoADirectory(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/f": "x"})
	if err := o.WriteFile("w", []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("w", "d"); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("Rename of a working copy onto a directory: %v", err)
	}
	mustRead(t, o, "w", "body")
	mustRead(t, o, "d/f", "x")
}

// unreadable lists and stats a file but cannot read it.
type unreadable struct{ *fakeBase }

func (unreadable) ReadFile(string) ([]byte, error) { return nil, errors.New("unreadable") }

func TestRenameOfAnUnreadableBaseFileChangesNothing(t *testing.T) {
	o, err := New(unreadable{&fakeBase{files: map[string]string{"a": "1"}}}, WithSpool(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("a", "b"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename of an unreadable file: %v", err)
	}
	if len(o.changes) != 0 {
		t.Fatalf("a failed rename left %d changes", len(o.changes))
	}
}

func TestRenameOverTheSpoolLimitKeepsTheSource(t *testing.T) {
	o, err := New(&fakeBase{files: map[string]string{"a": "0123456789"}}, WithSpool(t.TempDir()), WithLimits(Limits{MaxSpool: 5}))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("a", "b"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Rename over MaxSpool: %v", err)
	}
	mustRead(t, o, "a", "0123456789")
	if _, err := o.ReadFile("b"); err == nil {
		t.Fatal("a refused rename created the target")
	}
}

// statOnce answers the first Stat of a path and refuses the later ones, as a
// base that changes under the overlay does.
type statOnce struct {
	*fakeBase
	seen map[string]bool
}

func (s *statOnce) Stat(p string) (filesystem.Stat, error) {
	if s.seen[p] {
		return nil, errors.New("gone")
	}
	s.seen[p] = true
	return s.fakeBase.Stat(p)
}

func TestRenameOfABaseFileThatVanishedIsNotFound(t *testing.T) {
	b := &statOnce{fakeBase: &fakeBase{files: map[string]string{"a": "1"}}, seen: map[string]bool{}}
	o, err := New(b, WithSpool(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("a", "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename of a vanished file: %v", err)
	}
	if len(o.changes) != 0 {
		t.Fatalf("a failed rename left %d changes", len(o.changes))
	}
}

func TestADirectoryMadeOfChildrenBelowARemadeOneIsADirectory(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/s": "s"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d/x/f", []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d/x", []byte("over"), 0o644); !errors.Is(err, ErrIsDirectory) {
		t.Fatalf("WriteFile over d/x: %v", err)
	}
	if err := o.DeleteDir("d/x"); err != nil {
		t.Fatalf("DeleteDir d/x: %v", err)
	}
	if _, err := o.ReadFile("d/x/f"); err == nil {
		t.Fatal("d/x/f survived the deletion of d/x")
	}
}

func TestTheLiveCountFollowsEveryChange(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1"})
	if err := o.WriteFile("p/q/f", []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("p/q/f", "p/g"); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteFile("p/g"); err != nil {
		t.Fatal(err)
	}
	if len(o.below) != 0 {
		t.Fatalf("nothing live is left, but below = %v", o.below)
	}
}

func TestReplacingATombstoneCountsOnce(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/a": "1"})
	if err := o.WriteFile("d/b", []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.DeleteFile("d/a"); err != nil {
		t.Fatal(err)
	}
	if got := o.below["d"]; got != 1 {
		t.Fatalf("one live change below d, counted %d", got)
	}
	if err := o.WriteFile("d/a", []byte("3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := o.below["d"]; got != 2 {
		t.Fatalf("two live changes below d, counted %d", got)
	}
}

func TestMkDirOverADirectoryMadeOfChildrenKeepsThem(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/s": "s"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d/x/f", []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d/x", 0o755); !errors.Is(err, ErrExists) {
		t.Fatalf("MkDir over d/x: %v", err)
	}
	mustRead(t, o, "d/x/f", "f")
	// and the same where no deletion is involved
	if err := o.WriteFile("n/m/f", []byte("g"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("n/m", 0o755); !errors.Is(err, ErrExists) {
		t.Fatalf("MkDir over n/m: %v", err)
	}
	mustRead(t, o, "n/m/f", "g")
}
