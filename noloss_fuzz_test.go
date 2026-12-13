package overlay

import (
	"errors"
	"strings"
	"testing"
)

var noLossPaths = []string{"a", "b", "d", "d/e", "d/f", "d/e/g", "d/x/y", "b/c"}

func noLossReadable(o *Overlay) map[string]string {
	out := map[string]string{}
	for _, p := range append(noLossPaths, "z") {
		if b, err := o.ReadFile(p); err == nil {
			out[clean(p)] = string(b)
		}
	}
	return out
}

func noLossStat(o *Overlay) map[string]bool {
	out := map[string]bool{}
	for _, p := range noLossPaths {
		if _, err := o.Stat(p); err == nil {
			out[p] = true
		}
	}
	return out
}

func TestWriteBelowADeletedDirectoryIsRefusedAndMkDirLosesNothing(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/s": "secret"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d/f", []byte("live"), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("WriteFile below a deleted directory: %v", err)
	}
	if err := o.MkDir("d", 0); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("d/f", []byte("live"), 0); err != nil {
		t.Fatalf("WriteFile below the remade directory: %v", err)
	}
	if b, err := o.ReadFile("d/f"); err != nil || string(b) != "live" {
		t.Fatalf("d/f: %q %v", b, err)
	}
}

func TestRenameOfAFileIntoItselfOrBelowADeletedDirectoryIsRefused(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1", "d/s": "s"})
	if err := o.Rename("a", "a/c"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("Rename into itself: %v", err)
	}
	if b, err := o.ReadFile("a"); err != nil || string(b) != "1" {
		t.Fatalf("a after the refused rename: %q %v", b, err)
	}
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.Rename("a", "d/f"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Rename below a deleted directory: %v", err)
	}
	if b, err := o.ReadFile("a"); err != nil || string(b) != "1" {
		t.Fatalf("a after the second refused rename: %q %v", b, err)
	}
}

func TestMkDirBelowADeletedDirectoryOrAFileIsRefused(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"d/s": "secret", "a": "1"})
	if err := o.DeleteDir("d"); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d/x", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MkDir below a deleted directory: %v", err)
	}
	if _, err := o.Stat("d/x"); err == nil {
		t.Fatal("d/x exists though its parent is deleted")
	}
	if err := o.MkDir("d", 0); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("d/x", 0); err != nil {
		t.Fatalf("MkDir below the remade directory: %v", err)
	}
	if err := o.MkDir("a/x", 0); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("MkDir below a base file: %v", err)
	}
	if err := o.WriteFile("w", []byte("w"), 0); err != nil {
		t.Fatal(err)
	}
	if err := o.MkDir("w/x", 0); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("MkDir below a written file: %v", err)
	}
	if _, err := o.Stat("w/x"); err == nil {
		t.Fatal("w/x exists below a file")
	}
}

func TestWriteBelowAFileIsRefused(t *testing.T) {
	o, _ := newOverlay(t, map[string]string{"a": "1"})
	if err := o.WriteFile("a/c", []byte("x"), 0); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("WriteFile below a base file: %v", err)
	}
	if err := o.WriteFile("w", []byte("w"), 0); err != nil {
		t.Fatal(err)
	}
	if err := o.WriteFile("w/c", []byte("x"), 0); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("WriteFile below a written file: %v", err)
	}
	if b, err := o.ReadFile("w"); err != nil || string(b) != "w" {
		t.Fatalf("w: %q %v", b, err)
	}
}

// FuzzNoLoss: an operation that succeeds may make unreadable only what it names.
func FuzzNoLoss(f *testing.F) {
	f.Add([]byte{2, 2, 0, 4, 3, 2})
	f.Add([]byte{2, 2, 0, 4, 3, 2, 4, 20})
	f.Add([]byte{3, 2, 0, 4, 3, 4, 2, 2, 3, 2})
	f.Fuzz(func(t *testing.T, ops []byte) {
		o, err := New(&fakeBase{files: map[string]string{"a": "1", "d/e/g": "2", "d/f": "3"}}, WithSpool(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(ops); i += 2 {
			p := noLossPaths[int(ops[i+1])%len(noLossPaths)]
			to := noLossPaths[(int(ops[i+1])/8)%len(noLossPaths)]
			before := noLossReadable(o)
			seenBefore := noLossStat(o)
			var err error
			op := ops[i] % 5
			switch op {
			case 0:
				err = o.WriteFile(p, []byte{ops[i+1]}, 0)
			case 1:
				err = o.DeleteFile(p)
			case 2:
				err = o.DeleteDir(p)
			case 3:
				err = o.MkDir(p, 0)
			case 4:
				err = o.Rename(p, to)
			}
			after := noLossReadable(o)
			// A MkDir that succeeds, and any operation that fails, makes no
			// path stop existing (directories included, which hold no bytes).
			if op == 3 || err != nil {
				seenAfter := noLossStat(o)
				for name := range seenBefore {
					if !seenAfter[name] {
						t.Fatalf("op %d(%s) = %v made %s stop existing", op, p, err, name)
					}
				}
			}
			for name, body := range before {
				if _, ok := after[name]; ok {
					continue
				}
				if err != nil {
					t.Fatalf("op %d(%s) failed (%v) yet %s vanished", op, p, err, name)
				}
				switch op {
				case 1, 4, 0:
					if name == p {
						continue
					}
				case 2:
					if strings.HasPrefix(name, p+"/") || name == p {
						continue
					}
				}
				t.Fatalf("op %d(%s -> %s) lost %s=%q; before %v after %v", op, p, to, name, body, before, after)
			}
		}
	})
}
