package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
	"github.com/mayberuk/recall/internal/strip"
)

func mended(t *testing.T, blob []byte, head int) []entry {
	t.Helper()
	out, _ := mendedAt(t, blob, head)
	return out
}

// mendedAt also says where in blob each turn began.
func mendedAt(t *testing.T, blob []byte, head int) (out []entry, at []int) {
	t.Helper()
	m := &mender{r: bytes.NewReader(blob), size: int64(len(blob)), at: head, due: head > 0}
	var e entry
	for frame, ok := m.next(&e); ok; frame, ok = m.next(&e) {
		if !bytes.Equal(frame, appendEntry(nil, &e)) {
			t.Fatalf("turn %s came with bytes that are not its own", e.UUID)
		}
		out = append(out, entry{Turn: e.Clone(), Seq: e.Seq})
		at = append(at, int(m.off)+m.at-len(frame))
	}
	if m.err != nil {
		t.Fatal(m.err)
	}
	return out, at
}

// strayTurns is turns with everything an archive may hold that looks odd: no
// uuid, no time, no text, a tier from a later version, a text longer than the
// window, and a text that is itself full of small bytes.
func strayTurns(rnd *rand.Rand, n int) []entry {
	var out []entry
	for i := range n {
		e := entry{Turn: schema.Turn{
			Session: fmt.Sprintf("5d0b7c46-8d05-4e93-a712-%012d", rnd.IntN(5)),
			UUID:    fmt.Sprintf("8c1f7a52-1f5e-4a83-9d20-%012d", i),
			TS:      fmt.Sprintf("2026-08-09T10:%02d:%02d.000Z", i/60%60, i%60),
			Tier:    tierFiles[rnd.IntN(len(tierFiles))], Author: schema.AuthorAssistant,
			Repo: "example/repo", Branch: "main", CWD: "/checkout",
			Text: fmt.Sprintf("turn %d ", i) + strings.Repeat("some words & 'more' of them ", rnd.IntN(60)),
		}, Seq: rnd.IntN(3)}
		switch rnd.IntN(12) {
		case 0:
			e.UUID = ""
		case 1:
			e.UUID, e.TS = "", ""
		case 2:
			e.Text = ""
		case 3:
			e.Tier = "future"
		case 4:
			e.Text = strings.Repeat("long ", mendWindow/4)
		case 5:
			e.Text = strings.Repeat("\x00\x01\x18$", 200)
		}
		out = append(out, e)
	}
	return out
}

func TestAMenderReadsASoundFileWhole(t *testing.T) {
	want := strayTurns(rand.New(rand.NewPCG(3, 1)), 400)
	var blob []byte
	for i := range want {
		blob = appendEntry(blob, &want[i])
	}
	blob = append([]byte{0}, blob...)
	if got := mended(t, blob, 1); !slices.Equal(got, want) {
		t.Fatalf("read %d turns of %d, or not the same ones", len(got), len(want))
	}
}

// Damage may cost the turns it touches and no other. What comes out besides the
// turns that were there may only be a touched one: from where it began, or whole
// but for the session id the damage hit.
func TestDamageAnywhereCostsOnlyTheTurnsItTouches(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 2))
	for round := range 1000 {
		turns := strayTurns(rnd, 1+rnd.IntN(40))
		sound := []byte{0}
		var at []int
		for i := range turns {
			at = append(at, len(sound))
			sound = appendEntry(sound, &turns[i])
		}
		at = append(at, len(sound))

		from := 1 + rnd.IntN(len(sound)-1)
		to := min(len(sound), from+[]int{0, 1, 1, 3, 40, 5000}[rnd.IntN(6)])
		patch := make([]byte, []int{0, to - from, to - from, 1, 7, 300}[rnd.IntN(6)])
		for i := range patch {
			patch[i] = byte(rnd.Uint32())
		}
		if len(patch) == 1 && to == from+1 {
			patch[0] = sound[from] ^ 1<<rnd.IntN(8)
		}
		blob := slices.Concat(sound[:from], patch, sound[to:])

		began := map[int]bool{}
		var want []entry
		wholeButForItsSession := func(e entry) bool {
			return slices.ContainsFunc(turns, func(was entry) bool {
				was.Session = e.Session
				return was == e
			})
		}
		for i := range turns {
			switch {
			case at[i] < to && at[i+1] > from:
				began[at[i]] = true
			// A tier this build does not know is believed only right after a sound
			// turn.
			case at[i] >= from && turns[i].Tier == "future":
				began[at[i]+len(patch)-(to-from)] = true
			default:
				want = append(want, turns[i])
			}
		}
		got, starts := mendedAt(t, blob, 1)
		for i, e := range got {
			if !slices.Contains(turns, e) && !began[starts[i]] && !wholeButForItsSession(e) {
				t.Errorf("round %d, bytes %d to %d now %d: made up %+.200v", round, from, to, len(patch), e)
			}
		}
		for i, e := range want {
			if !slices.Contains(got, e) {
				t.Errorf("round %d, bytes %d to %d now %d: lost sound turn %d, %+.200v", round, from, to, len(patch), i, e)
			}
		}
		if t.Failed() {
			return
		}
	}
}

// A damaged text length can come out as just the distance to a later turn. What
// it then takes for text are the turns in between.
func TestALengthThatEndsAtALaterTurnHidesNoTurn(t *testing.T) {
	for _, tc := range []struct{ at, swallowed, turns int }{{3, 1, 12}, {0, 4, 12}, {8, 3, 12}} {
		turns := strayTurns(rand.New(rand.NewPCG(3, 3)), tc.turns)
		for i := range turns {
			turns[i].Tier, turns[i].Text = schema.TierConversation, fmt.Sprintf("turn %d", i)
		}
		blob := []byte{0}
		for i := range turns {
			if i != tc.at {
				blob = appendEntry(blob, &turns[i])
				continue
			}
			own := appendEntry(nil, &turns[i])
			text := len(own) - 1 - len(turns[i].Text)
			rest := own[text:]
			for j := range tc.swallowed {
				rest = appendEntry(rest, &turns[i+1+j])
			}
			blob = append(blob, own[:text-1]...)
			blob = binary.AppendUvarint(blob, uint64(len(rest)-1))
			blob = append(blob, rest[:len(own)-text]...)
		}
		want := slices.Delete(slices.Clone(turns), tc.at, tc.at+1)
		if got := mended(t, blob, 1); !slices.Equal(got, want) {
			t.Errorf("turn %d of %d swallowed %d: read %d turns, want every other one", tc.at, tc.turns, tc.swallowed, len(got))
		}
	}
}

// A block table damaged so that it reads on into the first turn says nothing of
// where that turn starts.
func TestATableThatRunsOnCostsNoTurn(t *testing.T) {
	looksRight := 0
	for round := range 200 {
		rnd := rand.New(rand.NewPCG(4, uint64(round)))
		want := strayTurns(rnd, 1+rnd.IntN(30))
		for i := range want {
			// The first turn is found by searching, and then a tier must be a known one.
			if want[i].Tier == "future" {
				want[i].Tier = schema.TierConversation
			}
		}
		blob, _ := encodeTier(want)
		marks, _, _ := parseHeader(blob, int64(len(blob)))
		blob[len(tierMagic)] = byte(len(marks) + 1 + rnd.IntN(3))
		path := t.TempDir() + "/conversation.turns"
		if err := os.WriteFile(path, blob, 0o644); err != nil {
			t.Fatal(err)
		}
		fr, err := openFramed(path)
		if err == nil {
			looksRight++
		} else if err != errUnframed {
			t.Fatal(err)
		}
		in, sound, err := fr.salvage()
		if err != nil || sound {
			t.Fatalf("round %d: sound %v, %v", round, sound, err)
		}
		var got []entry
		var e entry
		for _, ok := in.next(&e); ok; _, ok = in.next(&e) {
			got = append(got, entry{Turn: e.Clone(), Seq: e.Seq})
		}
		fr.close()
		if !slices.Equal(got, want) {
			t.Fatalf("round %d: %d turns were read of %d, or not the same ones", round, len(got), len(want))
		}
	}
	if looksRight == 0 {
		t.Error("no damaged table passed for a sound one, which is the case worth trying")
	}
}

// A turn whose text holds the bytes of another is one turn, as long as it ends
// where the next begins.
func TestATurnThatQuotesAnotherStaysWhole(t *testing.T) {
	want := strayTurns(rand.New(rand.NewPCG(5, 5)), 4)
	want[0].Session, want[0].UUID, want[0].Tier, want[0].Text = "s", "u", schema.TierConversation, "quoted"
	quoted := string(appendEntry(nil, &want[0]))
	want[1].Text = "before " + quoted + " after"
	want[2].Text = "cut short " + quoted[:len(quoted)-4]
	want[3].Text = "before " + quoted + " after"
	blob := []byte{0}
	for i := range want {
		blob = appendEntry(blob, &want[i])
	}
	if got := mended(t, blob, 1); !slices.Equal(got, want) {
		t.Errorf("read %d turns of %d, or not the same ones", len(got), len(want))
	}
}

// A later version's tier is believed where a turn has to start, and a file's
// first turn has to start where its table ends.
func TestAFirstTurnOfAnUnknownTierSurvivesDamageFurtherOn(t *testing.T) {
	turns := strayTurns(rand.New(rand.NewPCG(6, 6)), 5)
	turns[0].Tier = "future"
	blob, _ := encodeTier(turns)
	blob = blob[:len(blob)-1]
	path := t.TempDir() + "/conversation.turns"
	if err := os.WriteFile(path, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	fr, err := openFramed(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fr.close()
	in, sound, err := fr.salvage()
	if err != nil || sound {
		t.Fatalf("sound %v, %v", sound, err)
	}
	var first entry
	if _, ok := in.next(&first); !ok || first != turns[0] {
		t.Errorf("the first turn read is %+v, want %+v", first, turns[0])
	}
}

// asFirstFormat rewrites a store's files as recall 1.0.0 left them: no block
// table, no key file, no tails.
func asFirstFormat(t *testing.T, s *Store) {
	t.Helper()
	m, ok := s.loadMeta()
	if !ok {
		t.Fatal("no metadata")
	}
	m.Version, m.Keys, m.Tails = 2, nil, nil
	for _, tier := range tierFiles {
		b, err := os.ReadFile(s.TierPath(tier))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		_, head, ok := parseHeader(b, int64(len(b)))
		if !ok {
			t.Fatalf("%s has no header", tier)
		}
		b = append([]byte(oldMagic), b[head:]...)
		if err := os.WriteFile(s.TierPath(tier), b, 0o644); err != nil {
			t.Fatal(err)
		}
		m.Tiers[string(tier)] = tierState{Checksum: checksum(b), Bytes: int64(len(b)), Turns: m.Tiers[string(tier)].Turns}
	}
	if err := errors.Join(os.Remove(s.KeysPath()), s.writeMeta(m), s.writeChecksums()); err != nil {
		t.Fatal(err)
	}
}

func TestAnArchiveOfTheFirstFormatKeepsItsTurns(t *testing.T) {
	s, before := soloSessions(t)
	asFirstFormat(t, s)
	root := oneRecordCorpus(t, "s2", "u2", "2026-08-09T10:00:01.000Z", "bravo")
	s = storeDecodedBy(t, root, s.dir, strip.ClaudeCode())
	mustUpdate(t, s)
	after := mustTurns(t, s)
	for _, want := range before {
		if !slices.Contains(after, want) {
			t.Fatalf("turn %s is gone: %d turns of %d are left", want.UUID, len(after), len(before))
		}
	}
	if len(after) != len(before)+1 {
		t.Errorf("%d turns, want the %d there were and one more", len(after), len(before))
	}
}

func TestOneFlippedBitInTheFormatLineCostsNothing(t *testing.T) {
	want := strayTurns(rand.New(rand.NewPCG(7, 7)), 50)
	sound, _ := encodeTier(want)
	for bit := range len(tierMagic) * 8 {
		blob := slices.Clone(sound)
		blob[bit/8] ^= 1 << (bit % 8)
		path := t.TempDir() + "/conversation.turns"
		if err := os.WriteFile(path, blob, 0o644); err != nil {
			t.Fatal(err)
		}
		if got, sound := salvaged(t, path); sound || !slices.Equal(got, want) {
			t.Errorf("bit %d of byte %d: sound %v, %d turns of %d, or not the same ones", bit%8, bit/8, sound, len(got), len(want))
		}
	}
}

func salvaged(t *testing.T, path string) (out []entry, sound bool) {
	t.Helper()
	fr, err := openFramed(path)
	if err != nil && !errors.Is(err, errUnframed) {
		t.Fatal(err)
	}
	defer fr.close()
	in, sound, err := fr.salvage()
	if err != nil {
		t.Fatal(err)
	}
	var e entry
	for _, ok := in.next(&e); ok; _, ok = in.next(&e) {
		out = append(out, entry{Turn: e.Clone(), Seq: e.Seq})
	}
	if err := in.fault(); err != nil {
		t.Fatal(err)
	}
	return out, sound
}

// Next to damage a turn is searched for others hidden in it. Its own fields and
// text can come close to reading as one.
func TestATurnThatNearlyReadsAsAnotherSurvivesACutBehindIt(t *testing.T) {
	for name, change := range map[string]func(*entry){
		"a branch named after a tier":           func(e *entry) { e.Repo, e.Branch = "", "result" },
		"and a directory named after an author": func(e *entry) { e.Repo, e.Branch, e.CWD = "local", "result", "agent" },
		"lines as long as a line break says": func(e *entry) {
			e.Text = "words:\nabsolutely\nbackground\n2026-08-09\ninvocation\ncompletely\ndiscovered\neventually\nfoundation\ngeneration\nhelicopter\nimpossible\njournalist\n"
		},
	} {
		turns := make([]entry, 6)
		for i := range turns {
			turns[i] = entry{Turn: schema.Turn{
				Session: "5d0b7c46-8d05-4e93-a712-000000000001", UUID: fmt.Sprintf("8c1f7a52-1f5e-4a83-9d20-%012d", i),
				TS: "2026-08-09T10:00:00.000Z", Tier: schema.TierConversation, Author: schema.AuthorAssistant,
				Repo: "example/repo", Branch: "main", CWD: "/checkout", Text: "said",
			}}
		}
		change(&turns[4])
		blob, _ := encodeTier(turns)
		path := t.TempDir() + "/conversation.turns"
		if err := os.WriteFile(path, blob[:len(blob)-3], 0o644); err != nil {
			t.Fatal(err)
		}
		if got, sound := salvaged(t, path); sound || !slices.Equal(got, turns[:5]) {
			t.Errorf("%s: sound %v, %d turns of 5, or not the same ones", name, sound, len(got))
		}
	}
}

// Damage can shift the fields and still leave a block with the right number of
// turns and the right end.
func TestAFileWithControlCharactersInItsIdsIsDamaged(t *testing.T) {
	turns := strayTurns(rand.New(rand.NewPCG(8, 8)), 5)
	path := t.TempDir() + "/conversation.turns"
	for name, field := range map[string]*string{"session": &turns[2].Session, "uuid": &turns[2].UUID, "time": &turns[2].TS} {
		was := *field
		for _, garbled := range []bool{false, true} {
			if garbled {
				*field = "8c1f\x187a52"
			}
			blob, _ := encodeTier(turns)
			if err := os.WriteFile(path, blob, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, sound := salvaged(t, path); sound == garbled {
				t.Errorf("%s garbled %v: sound %v", name, garbled, sound)
			}
		}
		*field = was
	}
}

// A turn next to damage is found by searching, which believes only an author
// this build writes.
func TestATurnOfEveryAuthorIsFoundAgainPastDamage(t *testing.T) {
	for _, author := range authorCodes[1:] {
		turns := strayTurns(rand.New(rand.NewPCG(9, 9)), 3)
		for i := range turns {
			turns[i].Session, turns[i].UUID = "5d0b7c46-8d05-4e93-a712-000000000001", fmt.Sprintf("8c1f7a52-1f5e-4a83-9d20-%012d", i)
			turns[i].TS, turns[i].Tier, turns[i].Author, turns[i].Text = "2026-08-09T10:00:00.000Z", schema.TierConversation, author, "said"
		}
		blob := []byte{0}
		var at []int
		for i := range turns {
			at = append(at, len(blob))
			blob = appendEntry(blob, &turns[i])
		}
		for i := at[0]; i < at[1]; i++ {
			blob[i] = 0xff
		}
		if got := mended(t, blob, 1); !slices.Equal(got, turns[1:]) {
			t.Errorf("author %s: %d turns found past the damage, want the 2 there, or not the same ones", author, len(got))
		}
	}
}
