package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mayberuk/recall/internal/atomicfile"
	"github.com/mayberuk/recall/internal/schema"
)

// reposMagic heads a repo summary: for each block of one base tier file, the
// repos its turns carry, so a repo-scoped search decodes only the blocks that
// can hold its turns. It lives beside the tier file rather than in its header
// because an older build reads a header it does not know as no archive at all,
// and would rebuild over it.
const reposMagic = "recall-repos-2\n"

// fileID binds a summary to one base file. Every base file is replaced by
// rename, so a new file is a new inode; size and mtime guard a filesystem that
// reuses one, and ctime an in-place rewrite that restored the mtime. A write
// through another process's shared mapping can leave all of them unchanged:
// the summary relies on the archive's rule that a tier file is never written
// in place, the rule mapWhole's readers already depend on and `recall doctor`
// checks by checksum.
type fileID struct {
	dev, ino           uint64
	size, mtime, ctime int64
}

// summary is a decoded repo summary. head is the SHA-256 of the base file's
// magic and block table, which ties each entry of blocks to the block it
// describes.
type summary struct {
	id     fileID
	head   [sha256.Size]byte
	tiers  []string
	repos  []string
	blocks [][]uint32
}

func (s *Store) reposPath(tier schema.Tier) string {
	return filepath.Join(s.dir, string(fileFor(tier))+".repos")
}

// summarize writes a repo summary for each base file that lacks one matching
// it. It runs under the archive lock after an update, so a summary describes
// the base that update left; a crash between a base's rename and its summary's
// leaves a summary that no longer matches, which a reader ignores.
func (s *Store) summarize() {
	for _, tier := range tierFiles {
		data, id, ok := mapIdentified(s.TierPath(tier))
		if !ok {
			continue
		}
		if !summaryFresh(s.reposPath(tier), data, id) {
			if sm, ok := buildSummary(data, id); ok {
				_ = atomicfile.Write(s.reposPath(tier), sm.encode())
			}
		}
		unmap(data)
	}
}

// summaryFresh is readSummary followed by describes, without decoding the
// per-block lists: every update with nothing to write still checks all three
// summaries, and the real archive has 17,000 blocks.
func summaryFresh(path string, data []byte, id fileID) bool {
	b, ok := checkedSummary(path)
	if !ok {
		return false
	}
	r := summaryReader{b: b, off: len(reposMagic)}
	got := r.id()
	if r.bad || got != id || len(b)-r.off < sha256.Size {
		return false
	}
	f, _, ok := openFrames(data)
	return ok && sha256.Sum256(data[:f.off]) == [sha256.Size]byte(b[r.off:r.off+sha256.Size])
}

// checkedSummary is a summary file's body, once its magic and checksum hold.
func checkedSummary(path string) ([]byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < len(reposMagic)+sha256.Size || !bytes.HasPrefix(b, []byte(reposMagic)) {
		return nil, false
	}
	body := b[:len(b)-sha256.Size]
	if sha256.Sum256(body) != [sha256.Size]byte(b[len(body):]) {
		return nil, false
	}
	return body, true
}

// buildSummary walks every block of a base file for the repos and tier names
// its turns carry. The strings it keeps are copies, so data can be unmapped.
func buildSummary(data []byte, id fileID) (summary, bool) {
	f, marks, ok := openFrames(data)
	if !ok || (len(marks) == 0 && !f.done()) {
		return summary{}, false
	}
	sm := summary{id: id, head: sha256.Sum256(data[:f.off]), blocks: make([][]uint32, len(marks))}
	index := map[string]uint32{}
	tiers := map[string]bool{}
	var t schema.Turn
	for i, m := range marks {
		bf := frames{b: data[:m.end], off: m.off}
		var ids []uint32
		for range m.turns {
			if bf.done() {
				return summary{}, false
			}
			bf.turn(&t)
			bf.num()
			if bf.bad {
				return summary{}, false
			}
			ix, seen := index[t.Repo]
			if !seen {
				ix = uint32(len(sm.repos))
				index[t.Repo] = ix
				sm.repos = append(sm.repos, strings.Clone(t.Repo))
			}
			if !slices.Contains(ids, ix) {
				ids = append(ids, ix)
			}
			if !tiers[string(t.Tier)] {
				tiers[string(t.Tier)] = true
				sm.tiers = append(sm.tiers, strings.Clone(string(t.Tier)))
			}
		}
		if bf.off != m.end {
			return summary{}, false
		}
		sm.blocks[i] = ids
	}
	slices.Sort(sm.tiers)
	return sm, true
}

// describes reports whether sm was built from exactly this mapped file.
func (sm summary) describes(data []byte, id fileID) bool {
	if sm.id != id {
		return false
	}
	f, marks, ok := openFrames(data)
	return ok && len(marks) == len(sm.blocks) && sha256.Sum256(data[:f.off]) == sm.head
}

func (sm summary) encode() []byte {
	b := []byte(reposMagic)
	b = binary.AppendUvarint(b, sm.id.dev)
	b = binary.AppendUvarint(b, sm.id.ino)
	b = binary.AppendUvarint(b, uint64(sm.id.size))
	b = binary.AppendUvarint(b, uint64(sm.id.mtime))
	b = binary.AppendUvarint(b, uint64(sm.id.ctime))
	b = append(b, sm.head[:]...)
	b = binary.AppendUvarint(b, uint64(len(sm.tiers)))
	for _, t := range sm.tiers {
		b = appendStr(b, t)
	}
	b = binary.AppendUvarint(b, uint64(len(sm.repos)))
	for _, r := range sm.repos {
		b = appendStr(b, r)
	}
	b = binary.AppendUvarint(b, uint64(len(sm.blocks)))
	for _, ids := range sm.blocks {
		b = binary.AppendUvarint(b, uint64(len(ids)))
		for _, ix := range ids {
			b = binary.AppendUvarint(b, uint64(ix))
		}
	}
	sum := sha256.Sum256(b)
	return append(b, sum[:]...)
}

// readSummary decodes a summary file. A truncated, damaged or unknown file is
// not an error: the reader falls back to reading the tier whole.
func readSummary(path string) (summary, bool) {
	body, ok := checkedSummary(path)
	if !ok {
		return summary{}, false
	}
	r := summaryReader{b: body, off: len(reposMagic)}
	var sm summary
	sm.id = r.id()
	if r.bad || len(body)-r.off < sha256.Size {
		return summary{}, false
	}
	copy(sm.head[:], body[r.off:])
	r.off += sha256.Size
	sm.tiers = r.strs()
	sm.repos = r.strs()
	n := r.count()
	sm.blocks = make([][]uint32, 0, n)
	for range n {
		k := r.count()
		ids := make([]uint32, 0, k)
		for range k {
			ix := r.num()
			if ix >= uint64(len(sm.repos)) {
				return summary{}, false
			}
			ids = append(ids, uint32(ix))
		}
		sm.blocks = append(sm.blocks, ids)
	}
	if r.bad || r.off != len(body) {
		return summary{}, false
	}
	return sm, true
}

type summaryReader struct {
	b   []byte
	off int
	bad bool
}

func (r *summaryReader) id() fileID {
	return fileID{dev: r.num(), ino: r.num(), size: int64(r.num()), mtime: int64(r.num()), ctime: int64(r.num())}
}

func (r *summaryReader) num() uint64 {
	if r.bad {
		return 0
	}
	v, w := binary.Uvarint(r.b[r.off:])
	if w <= 0 {
		r.bad = true
		return 0
	}
	r.off += w
	return v
}

// count is a length prefix, refused when it exceeds the bytes left: every
// counted item takes at least one byte.
func (r *summaryReader) count() int {
	n := r.num()
	if n > uint64(len(r.b)-r.off) {
		r.bad = true
		return 0
	}
	return int(n)
}

func (r *summaryReader) strs() []string {
	n := r.count()
	out := make([]string, 0, n)
	for range n {
		k := r.count()
		if r.bad {
			return nil
		}
		out = append(out, string(r.b[r.off:r.off+k]))
		r.off += k
	}
	return out
}

// picks is which of a base file's blocks can hold a turn whose repo keep
// accepts. ok is false when the summary cannot be trusted for this file, or
// names a tier this build does not know: a reader that skips such a block
// would not see the tier it should report.
func (sm summary) picks(keep func(string) bool) ([]bool, bool) {
	for _, t := range sm.tiers {
		if !slices.Contains(tierFiles, schema.Tier(t)) {
			return nil, false
		}
	}
	accept := make([]bool, len(sm.repos))
	for i, r := range sm.repos {
		accept[i] = keep(r)
	}
	out := make([]bool, len(sm.blocks))
	for i, ids := range sm.blocks {
		for _, ix := range ids {
			if accept[ix] {
				out[i] = true
				break
			}
		}
	}
	return out, true
}
