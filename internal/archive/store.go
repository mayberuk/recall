package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/schema"
)

// tierFiles is the partition, and the order the files are written and read in.
var tierFiles = []schema.Tier{schema.TierConversation, schema.TierInvocation, schema.TierResult}

// fileFor places a turn. A tier this build does not know goes in the
// conversation file, which is the one every search reads: an unrecognised tier
// is then over-searched rather than silently dropped.
func fileFor(tier schema.Tier) schema.Tier {
	switch tier {
	case schema.TierInvocation, schema.TierResult:
		return tier
	}
	return schema.TierConversation
}

// tierState is one tier file's integrity record. Every tier is covered, because
// once the raw transcripts age out a truncated one cannot be reconciled against
// anything.
type tierState struct {
	Checksum string `json:"checksum"`
	Bytes    int64  `json:"bytes"`
	Turns    int    `json:"turns"`
}

type meta struct {
	Version     int                  `json:"version"`
	Decoder     int                  `json:"decoder,omitempty"`
	Tiers       map[string]tierState `json:"tiers"`
	Turns       int                  `json:"turns"`
	Sessions    int                  `json:"sessions"`
	ContentFrom string               `json:"content_from"`
	ContentTo   string               `json:"content_to"`
	LiveFrom    string               `json:"live_from"`
	LiveFiles   int                  `json:"live_files"`
	MaxFileSkew int64                `json:"max_file_skew"`
	MaxSkewFile string               `json:"max_skew_file"`

	// MTimes carries the mtime each marked file had when it was last read. The
	// cursor's pinned line format has room for a length and nothing else, and
	// "mtime moved without growth" cannot be detected without the previous
	// value. A file missing from this map is re-read whole.
	MTimes map[string]int64 `json:"mtimes"`

	// Oldest is each file's own oldest record timestamp, which is what the
	// per-file skew is measured against. A resumed read only sees the new bytes,
	// so this is carried forward rather than recomputed.
	Oldest map[string]int64 `json:"oldest"`

	// Tails records each tier's tail file: turns archived since the last fold,
	// kept apart so an update writes them and not the whole base. Absent means
	// no tail.
	Tails map[string]tierState `json:"tails,omitempty"`

	// Owed is the transcripts an older decoder may have read that this one has
	// not read whole yet. Their turns keep that decoder's authors until then.
	Owed []string `json:"owed,omitempty"`

	// Keys records the key index over the base files. Turns counts its records.
	Keys *tierState `json:"keys,omitempty"`
}

func (s *Store) loadMeta() (meta, bool) {
	// Stat before reading: a write landing between the two leaves an older
	// stamp, so the next metaChanged reloads rather than missing it.
	s.metaAt, _ = os.Stat(s.MetaPath())
	data, err := os.ReadFile(s.MetaPath())
	if err != nil {
		return meta{}, false
	}
	var m meta
	if err := json.Unmarshal(data, &m); err != nil {
		return meta{}, false
	}
	// Version 2 is version 3 with no tail and no key index, both of which an
	// update derives, so it is read rather than rebuilt from a session store
	// cleanup may already have emptied.
	if m.Version != formatVersion && m.Version != 2 {
		return meta{}, false
	}
	s.noteTails(m)
	return m, true
}

// metaChanged reports whether the metadata file is no longer the one loadMeta
// last read. Every write replaces it by rename, so a new file is a new inode.
func (s *Store) metaChanged() bool {
	now, err := os.Stat(s.MetaPath())
	if err != nil || s.metaAt == nil {
		return true
	}
	return !os.SameFile(now, s.metaAt) || now.Size() != s.metaAt.Size() || !now.ModTime().Equal(s.metaAt.ModTime())
}

func (s *Store) noteTails(m meta) {
	s.tails, s.tailsKnown = 0, true
	for i, tier := range tierFiles {
		if m.Tails[string(tier)].Bytes > 0 {
			s.tails |= 1 << i
		}
	}
}

// tailHint reports whether the metadata last read or written names a tail for
// tier.
func (s *Store) tailHint(tier schema.Tier) bool {
	if !s.tailsKnown {
		s.loadMeta()
	}
	i := slices.Index(tierFiles, fileFor(tier))
	return i >= 0 && s.tails&(1<<i) != 0
}

// filesFor is the tier files holding the wanted tiers, in read order.
func filesFor(want []schema.Tier) []schema.Tier {
	if len(want) == 0 {
		want = tierFiles
	}
	files := make([]schema.Tier, 0, len(tierFiles))
	for _, tier := range want {
		if file := fileFor(tier); !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	return files
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func checksumFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	n, err := io.Copy(sum, f)
	return hex.EncodeToString(sum.Sum(nil)), n, err
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func unstamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *Store) writeMeta(m meta) error {
	if err := atomicfile.WriteJSON(s.MetaPath(), m); err != nil {
		return fperr.New(fperr.AtomicWriteFailed, "cannot write the archive metadata: %v", err)
	}
	s.metaAt, _ = os.Stat(s.MetaPath())
	s.noteTails(m)
	return nil
}

// sidecarNames are the files the checksums sidecar covers, in the order it lists
// them, which is what makes it byte-identical between two runs of one corpus.
var sidecarNames = []string{cursorName, metaName}

func (s *Store) writeChecksums() error {
	var b strings.Builder
	for _, name := range sidecarNames {
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			return fperr.New(fperr.AtomicWriteFailed, "cannot digest %s: %v", name, err)
		}
		b.WriteString(checksum(data))
		b.WriteString("  ")
		b.WriteString(name)
		b.WriteByte('\n')
	}
	if err := atomicfile.Write(s.ChecksumsPath(), []byte(b.String())); err != nil {
		return fperr.New(fperr.AtomicWriteFailed, "cannot write the checksums: %v", err)
	}
	return nil
}

// checksums reads the sidecar. ok is false when it is absent or malformed, both
// of which mean the store's integrity cannot be shown and the next update
// rebuilds rather than trusting it.
func (s *Store) checksums() (map[string]string, bool) {
	data, err := os.ReadFile(s.ChecksumsPath())
	if err != nil {
		return nil, false
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		digest, name, found := strings.Cut(line, "  ")
		if !found || len(digest) != 64 || name == "" {
			return nil, false
		}
		out[name] = digest
	}
	return out, len(out) == len(sidecarNames)
}

// digestOf hashes one of the store's own files. ok is false when it is missing.
func (s *Store) digestOf(name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return "", false
	}
	return checksum(data), true
}

// Coverage reads the two boundaries the last update recorded.
func (s *Store) Coverage() (Coverage, error) {
	m, ok := s.loadMeta()
	if !ok {
		return Coverage{}, fperr.New(fperr.BadArchive, "no readable archive metadata at %s", s.MetaPath())
	}
	return coverageOf(m), nil
}

func coverageOf(m meta) Coverage {
	return Coverage{
		LiveFrom:    unstamp(m.LiveFrom),
		LiveFiles:   m.LiveFiles,
		ContentFrom: unstamp(m.ContentFrom),
		ContentTo:   unstamp(m.ContentTo),
		Turns:       m.Turns,
		Sessions:    m.Sessions,
		MaxFileSkew: time.Duration(m.MaxFileSkew),
		MaxSkewFile: m.MaxSkewFile,
	}
}
