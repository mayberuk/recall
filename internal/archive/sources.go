package archive

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mayberuk/recall/internal/schema"
)

// extraRooter is a Provider whose sessions are also found outside Root. It
// names each real directory once, and Root's own not at all.
type extraRooter interface{ ExtraRoots() []string }

// documenter is a Provider that also keeps words outside its transcripts, in
// plain files read whole. emit returning false stops the read.
type documenter interface {
	IsDocument(rel string) bool
	Document(root, rel string, emit func(schema.Turn) bool) error
}

// Folder is how much of one session store the archive has taken in.
type Folder struct {
	Path      string `json:"path"`
	Chats     int    `json:"chats"`
	ChatsIn   int    `json:"chats_archived"`
	Helpers   int    `json:"helpers"`
	HelpersIn int    `json:"helpers_archived"`
	Outputs   int    `json:"outputs"`
	OutputsIn int    `json:"outputs_archived"`
}

// Complete reports whether everything listed in the folder is archived.
func (f Folder) Complete() bool {
	return f.Chats == f.ChatsIn && f.Helpers == f.HelpersIn && f.Outputs == f.OutputsIn
}

// ExtraRoots is every directory p reads besides its Root.
func ExtraRoots(p Provider) []string {
	if x, ok := p.(extraRooter); ok {
		return x.ExtraRoots()
	}
	return nil
}

func (s *Store) rootOf(folder int) string {
	if folder == 0 {
		return s.root
	}
	return s.extra[folder-1]
}

// keyPath is the file a cursor key names. A file under Root is keyed by its path
// inside it, as every existing archive has it; one under an extra root by its
// whole path, so the same session in two folders is two keys.
func (s *Store) keyPath(key string) string {
	if p := filepath.FromSlash(key); filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.root, filepath.FromSlash(key))
}

// carry keeps the marks of files under an extra root this run was not told of,
// so that a run without the setting does not make the next one reread them all.
func (s *Store) carry(was, now marksets) {
	for key, mark := range was.mark {
		path := filepath.FromSlash(key)
		if !filepath.IsAbs(path) || s.underExtra(path) || !fileExists(path) {
			continue
		}
		now.mark[key] = mark
		if m, ok := was.mtime[key]; ok {
			now.mtime[key] = m
		}
		if o, ok := was.oldest[key]; ok {
			now.oldest[key] = o
		}
	}
}

func (s *Store) underExtra(path string) bool {
	return slices.ContainsFunc(s.extra, func(root string) bool {
		return strings.HasPrefix(path, root+string(filepath.Separator))
	})
}

// folders counts what each root holds against what now has a mark.
func (s *Store) folders(sources []source, now marksets, unreadable []string) []Folder {
	roots := append([]string{s.root}, s.extra...)
	out := make([]Folder, len(roots))
	for i, r := range roots {
		out[i].Path = r
	}
	for _, src := range sources {
		f := &out[src.folder]
		_, in := now.mark[src.rel]
		in = in && !slices.Contains(unreadable, src.rel)
		total, done := &f.Chats, &f.ChatsIn
		switch {
		case src.document:
			total, done = &f.Outputs, &f.OutputsIn
		case strings.Contains("/"+src.inner, "/subagents/"):
			total, done = &f.Helpers, &f.HelpersIn
		}
		*total++
		if in {
			*done++
		}
	}
	if _, err := os.Stat(s.root); os.IsNotExist(err) {
		return out[1:]
	}
	return out
}
