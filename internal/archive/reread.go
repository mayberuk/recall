package archive

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mayberuk/recall/internal/schema"
)

// Stale reports an archive with turns an older decoder wrote that the next
// Update can reread.
func (s *Store) Stale() bool {
	m, ok := s.loadMeta()
	if !ok || m.Decoder < decoderVersion {
		return s.holdsTurns()
	}
	return slices.ContainsFunc(m.Owed, func(rel string) bool {
		return readable(filepath.Join(s.root, filepath.FromSlash(rel)))
	})
}

// owedFiles is meta.Owed as this run starts. An older archive owes every file
// its cursor names and every file on disk.
func owedFiles(prev meta, older bool, marks map[string]int64, sources []source) map[string]bool {
	owed := map[string]bool{}
	if !older {
		for _, rel := range prev.Owed {
			owed[rel] = true
		}
		return owed
	}
	for rel := range marks {
		owed[rel] = true
	}
	for _, src := range sources {
		owed[src.rel] = true
	}
	return owed
}

// readable reads the file through, so that one with a bad block is not taken
// for one that can be reread.
func readable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(io.Discard, f)
	return err == nil
}

func (s *Store) holdsTurns() bool {
	for _, tier := range tierFiles {
		if fileExists(s.TierPath(tier)) || fileExists(s.TailPath(tier)) {
			return true
		}
	}
	return false
}

// authorCodes numbers the authors so that a record met costs one byte to
// remember. Zero is an author this build does not know.
var authorCodes = [...]schema.Author{
	"", schema.AuthorHuman, schema.AuthorAssistant, schema.AuthorAgent, schema.AuthorSystem, schema.AuthorUnknown,
}

func authorCode(a schema.Author) uint8 {
	return uint8(max(slices.Index(authorCodes[:], a), 0))
}

// reauthored is a stream of archived turns, each with the author its transcript
// gives it now. A record this run did not read keeps the author it has, so a
// turn whose transcript is gone is copied as it was. Author is the last key the
// order looks at for a turn with a uuid, so changing it moves nothing.
type reauthored struct {
	stream
	seen  map[digest]uint8
	frame []byte
}

func (r *reauthored) next(e *entry) ([]byte, bool) {
	frame, ok := r.stream.next(e)
	if !ok || e.UUID == "" {
		return frame, ok
	}
	code := r.seen[dedupDigest(e)]
	if code == 0 || authorCodes[code] == e.Author {
		return frame, true
	}
	e.Author = authorCodes[code]
	r.frame = appendEntry(r.frame[:0], e)
	return r.frame, true
}

// sessionDir is where one session ran.
type sessionDir struct{ session, cwd string }

// notePlace remembers the repo an archived turn was filed under. A checkout may
// be gone by the time of a reread, and a message found then belongs where the
// rest of its session is.
func notePlace(places map[sessionDir]string, e *entry) {
	if e.Repo == "" || e.CWD == "" {
		return
	}
	if _, ok := places[sessionDir{e.Session, e.CWD}]; !ok {
		places[sessionDir{strings.Clone(e.Session), strings.Clone(e.CWD)}] = strings.Clone(e.Repo)
	}
}
