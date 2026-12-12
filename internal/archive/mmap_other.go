//go:build !(linux || darwin)

package archive

func mapWhole(path string) ([]byte, error) { return readWhole(path) }

// lockDir is a no-op where flock is unavailable: concurrent updates there are
// last-rename-wins.
func lockDir(string) (func(), error) { return func() {}, nil }
