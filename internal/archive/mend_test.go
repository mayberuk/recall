package archive

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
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

func TestAFileOfAnEarlierFormatIsNotMended(t *testing.T) {
	e := entry{Turn: schema.Turn{Session: "s", UUID: "u", Tier: schema.TierConversation, Text: "x"}}
	path := t.TempDir() + "/conversation.turns"
	for magic, want := range map[string]int{oldMagic: 0, "recall-turns-X\n": 1} {
		if err := os.WriteFile(path, appendEntry([]byte(magic), &e), 0o644); err != nil {
			t.Fatal(err)
		}
		fr, err := openFramed(path)
		if err != errUnframed {
			t.Fatalf("opening %q: %v", magic, err)
		}
		in, sound, err := fr.salvage()
		if err != nil || sound {
			t.Fatalf("%q: sound %v, %v", magic, sound, err)
		}
		n := 0
		var got entry
		for _, ok := in.next(&got); ok; _, ok = in.next(&got) {
			n++
		}
		fr.close()
		if n != want {
			t.Errorf("under %q, %d turns were read, want %d", magic, n, want)
		}
	}
}
