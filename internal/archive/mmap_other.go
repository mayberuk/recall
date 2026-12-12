//go:build !(linux || darwin)

package archive

func mapWhole(path string) ([]byte, error) { return readWhole(path) }

// mapIdentified maps nothing here, so a scoped read always reads tiers whole.
func mapIdentified(string) ([]byte, fileID, bool) { return nil, fileID{}, false }

func unmap([]byte) {}

// lockDir is a no-op where flock is unavailable: concurrent updates there are
// last-rename-wins.
func lockDir(string) (func(), error) { return func() {}, nil }
