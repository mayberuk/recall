//go:build linux || darwin

package archive

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mayberuk/recall/internal/atomicfile"
)

// identify is the identity a repo summary is matched against. ok is false where
// the platform offers none.
func identify(info os.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{
		dev: uint64(st.Dev), ino: uint64(st.Ino),
		size: info.Size(), mtime: info.ModTime().UnixNano(), ctime: ctimeOf(st),
	}, true
}

// sweep removes the temp files killed runs left in the archive directory. The
// caller holds the write lock, but releases before 1.3.0 wrote without it, so
// only a day-old file is certainly nobody's.
func sweep(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), atomicfile.TempPrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// lockDir holds an exclusive advisory lock on the archive directory until the
// returned func runs, so two processes never fold the same new turns in twice
// or race each other's renames. Readers take no lock: see Group.Open.
func lockDir(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
