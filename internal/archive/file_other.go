//go:build !(linux || darwin)

package archive

import "os"

// identify names no file here, so no repo summary is written or trusted and a
// scoped read visits every block.
func identify(os.FileInfo) (fileID, bool) { return fileID{}, false }

// lockDir is a no-op where flock is unavailable: concurrent updates there are
// last-rename-wins.
func lockDir(string) (func(), error) { return func() {}, nil }

// sweep removes nothing here: with no lock, a temp file may still be in use.
func sweep(string) {}
