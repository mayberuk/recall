package archive

import (
	"fmt"
	"os"

	"github.com/mayberuk/recall/internal/schema"
)

// TierReport is one tier file's integrity result.
type TierReport struct {
	Tier     schema.Tier
	Path     string
	Bytes    int64
	Turns    int
	Checksum string
	Expected string
}

// Report is what `recall doctor` prints. Once the raw transcripts have aged out
// there is nothing left to reconcile the archive against, so a corrupt or
// truncated tier has to be detectable rather than merely wrong.
type Report struct {
	Dir      string
	OK       bool
	Tiers    []TierReport
	MetaOK   bool
	CursorOK bool
	Turns    int
	Sessions int
	Coverage Coverage
	Problems []string
}

// Verify recomputes every tier's checksum, walks its frames, and checks the
// record counts against the metadata.
func (s *Store) Verify() (Report, error) {
	rep := Report{Dir: s.dir}

	want, sidecarOK := s.checksums()
	if !sidecarOK {
		rep.Problems = append(rep.Problems, "checksums are missing or malformed; the store cannot show its own integrity")
	}
	for _, name := range sidecarNames {
		got, present := s.digestOf(name)
		covered := sidecarOK && present && got == want[name]
		if name == metaName {
			rep.MetaOK = covered
		} else {
			rep.CursorOK = covered
		}
		if sidecarOK && !covered {
			rep.Problems = append(rep.Problems, fmt.Sprintf("%s does not match its recorded checksum", name))
		}
	}

	m, ok := s.loadMeta()
	if !ok {
		rep.Problems = append(rep.Problems, "archive metadata is missing or unreadable")
		return rep, nil
	}
	rep.Coverage = coverageOf(m)

	sessions := map[string]bool{}
	for _, tier := range tierFiles {
		want := m.Tiers[string(tier)]
		tr := TierReport{Tier: tier, Path: s.TierPath(tier), Expected: want.Checksum}
		turns, ok := s.verifyFile(&rep, string(tier)+" tier", tr.Path, want, sessions, &tr)
		if ok {
			rep.Turns += turns
		}
		rep.Tiers = append(rep.Tiers, tr)

		tail := m.Tails[string(tier)]
		var tailReport TierReport
		turns, ok = s.verifyFile(&rep, string(tier)+" tail", s.TailPath(tier), tail, sessions, &tailReport)
		if ok {
			rep.Turns += turns
		}
	}
	rep.Sessions = len(sessions)

	if m.Keys != nil {
		data, err := readWhole(s.KeysPath())
		switch {
		case err != nil:
			rep.Problems = append(rep.Problems, fmt.Sprintf("key index is unreadable: %v", err))
		case checksum(data) != m.Keys.Checksum || int64(len(data)) != m.Keys.Bytes:
			rep.Problems = append(rep.Problems, "key index does not match the metadata; the next update rebuilds it")
		}
	}

	if rep.Turns != m.Turns {
		rep.Problems = append(rep.Problems, fmt.Sprintf("archive holds %d turns, metadata says %d", rep.Turns, m.Turns))
	}
	if _, parses := s.loadCursor(); !parses {
		rep.Problems = append(rep.Problems, "cursor does not parse; the next update re-reads every file")
	}

	rep.OK = len(rep.Problems) == 0
	return rep, nil
}

// verifyFile checks one framed file against its recorded state: checksum, size,
// clean framing and turn count. A file the state says is empty may be absent.
func (s *Store) verifyFile(rep *Report, what, path string, want tierState, sessions map[string]bool, tr *TierReport) (int, bool) {
	data, err := readTierFile(path)
	if err != nil {
		if os.IsNotExist(err) && want.Bytes == 0 {
			return 0, true
		}
		rep.Problems = append(rep.Problems, fmt.Sprintf("%s is unreadable: %v", what, err))
		return 0, false
	}
	tr.Bytes = int64(len(data))
	tr.Checksum = checksum(data)
	if tr.Checksum != want.Checksum {
		rep.Problems = append(rep.Problems, fmt.Sprintf("%s checksum does not match the metadata", what))
	}
	if tr.Bytes != want.Bytes {
		rep.Problems = append(rep.Problems, fmt.Sprintf("%s is %d bytes, metadata says %d", what, tr.Bytes, want.Bytes))
	}
	clean := walkFrames(data, func(e *entry, _ []byte) {
		tr.Turns++
		sessions[e.Session] = true
	})
	switch {
	case !clean:
		rep.Problems = append(rep.Problems, fmt.Sprintf("%s does not frame cleanly; it ends mid-record", what))
	case tr.Turns != want.Turns:
		rep.Problems = append(rep.Problems, fmt.Sprintf("%s holds %d turns, metadata says %d", what, tr.Turns, want.Turns))
	}
	return tr.Turns, true
}
