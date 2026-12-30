//go:build linux || darwin

package archive

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestALeftoverTempFileGoesOnlyUnderTheArchiveLock(t *testing.T) {
	s := newStore(t, t.TempDir())
	mustUpdate(t, s)

	left := filepath.Join(s.Dir(), ".recall-tmp-3442141329")
	kept := []string{".recall-spill-1", "recall-tmp-1", "notes.recall-tmp-1", filepath.Join("sub", ".recall-tmp-2")}
	fresh := ".recall-tmp-9"
	old := time.Now().Add(-25 * time.Hour)
	for _, name := range append(kept, filepath.Base(left), fresh) {
		path := filepath.Join(s.Dir(), name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if name != fresh {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}

	unlock, err := lockDir(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Update()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("an update ran while another run held the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if !fileExists(left) {
		t.Error("the temp file was removed while another run held the lock")
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if fileExists(left) {
		t.Error("the leftover temp file is still there")
	}
	for _, name := range append(kept, fresh) {
		if !fileExists(filepath.Join(s.Dir(), name)) {
			t.Errorf("%s was removed", name)
		}
	}
}
