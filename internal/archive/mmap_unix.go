//go:build linux || darwin

package archive

import (
	"os"
	"syscall"
)

// mapWhole maps path read-only for the life of the process. The mapping is
// never unmapped: decoded turns hold strings that point into it, and nothing
// tracks when the last of them dies. That is safe only because every archive
// file is replaced by rename and never rewritten in place, so a mapped inode
// keeps its bytes even after an update swaps the name.
func mapWhole(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size <= 0 || info.IsDir() || int64(int(size)) != size {
		return readWhole(path)
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return readWhole(path)
	}
	return b, nil
}

// mapIdentified maps path like mapWhole and returns the identity of the file it
// mapped, taken from the same open file: a rename between a stat and a map could
// otherwise pair one file's bytes with another's identity. ok is false wherever
// no mapping is made — heap reads, a missing or empty file, a failed map.
func mapIdentified(path string) ([]byte, fileID, bool) {
	if heapReads.Load() {
		return nil, fileID{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fileID{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fileID{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	size := info.Size()
	if !ok || size <= 0 || info.IsDir() || int64(int(size)) != size {
		return nil, fileID{}, false
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fileID{}, false
	}
	return b, fileID{dev: uint64(st.Dev), ino: uint64(st.Ino), size: size, mtime: info.ModTime().UnixNano(), ctime: ctimeOf(st)}, true
}

// unmap releases a mapping nothing decoded from it still points into.
func unmap(b []byte) { _ = syscall.Munmap(b) }

// lockDir holds an exclusive advisory lock on the archive directory until the
// returned func runs, so two processes never fold the same new turns in twice
// or race each other's renames. Readers take no lock: see Store.Turns.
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
