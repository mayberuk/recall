package strip

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

type content = map[string]any

func said(text string) content { return content{"type": "text", "text": text} }
func ran(command string) content {
	return content{"type": "tool_use", "name": "Bash", "input": content{"command": command}}
}
func got(output string) content { return content{"type": "tool_result", "content": output} }

// recordAt is one transcript line as the reader would hand it over, at a given
// place in its file.
func recordAt(t *testing.T, offset int64, typ, session, uuid, role string, blocks ...content) jsonl.Record {
	t.Helper()
	rec := content{"type": typ, "sessionId": session, "message": content{"role": role, "content": blocks}}
	if uuid != "" {
		rec["uuid"] = uuid
	}
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := jsonl.Parse(jsonl.Line{Offset: offset, Bytes: line, Length: len(line)})
	if !ok {
		t.Fatalf("did not parse: %s", line)
	}
	return r
}

func textsOf(turns []schema.Turn) []string {
	var out []string
	for _, t := range turns {
		out = append(out, string(t.Tier)+": "+t.Text)
	}
	return out
}

func decoded(t *testing.T, d archiveDecoder, rec jsonl.Record) []string {
	t.Helper()
	turns, produced := d.Turns(rec)
	if produced != (len(turns) > 0) {
		t.Fatalf("Turns reported produced=%v with %d turns", produced, len(turns))
	}
	return textsOf(turns)
}

const reminder = "<system-reminder>\nThe task list is empty.\n</system-reminder>"

func TestARequestKeepsOnlyWhatTheTranscriptDoesNotAlreadyHold(t *testing.T) {
	d := ClaudeCode().Decoder("a.jsonl")
	for i, rec := range []jsonl.Record{
		recordAt(t, 0, "user", "s", "u1", "user", said("bump the build number")),
		recordAt(t, 100, "assistant", "s", "u2", "assistant", said("reading it first"), ran("cat version.txt")),
		recordAt(t, 200, "user", "s", "u3", "user", got("1817")),
	} {
		if len(decoded(t, d, rec)) == 0 {
			t.Fatalf("record %d yielded nothing", i)
		}
	}
	for _, c := range []struct {
		what string
		rec  jsonl.Record
		want []string
	}{
		{"a prompt with a reminder beside it",
			recordAt(t, 300, requestRecord, "s", "", "user", said("bump the build number"), said(reminder)),
			[]string{"conversation: " + reminder}},
		{"a reply whose words and call are both held",
			recordAt(t, 400, requestRecord, "s", "", "assistant", said("reading it first"), ran("cat version.txt")),
			nil},
		{"a result that is held and one that is not",
			recordAt(t, 500, requestRecord, "s", "", "user", got("1817"), got("1818")),
			[]string{"result: 1818"}},
		{"the reminder a second time",
			recordAt(t, 600, requestRecord, "s", "", "user", said(reminder)),
			nil},
		{"text that differs in one byte",
			recordAt(t, 700, requestRecord, "s", "", "user", said("bump the build number.")),
			[]string{"conversation: bump the build number."}},
		{"words held as a result, now said",
			recordAt(t, 800, requestRecord, "s", "", "user", said("1817")),
			[]string{"conversation: 1817"}},
		{"another session's prompt",
			recordAt(t, 900, requestRecord, "s2", "", "user", said("bump the build number")),
			[]string{"conversation: bump the build number"}},
	} {
		if got := decoded(t, d, c.rec); !slices.Equal(got, c.want) {
			t.Errorf("%s: archived %q, want %q", c.what, got, c.want)
		}
	}
}

// Only a request copies. Anything a person or a model wrote twice was said twice.
func TestAnOrdinaryRecordIsNeverTrimmed(t *testing.T) {
	d := ClaudeCode().Decoder("a.jsonl")
	for i := range 3 {
		rec := recordAt(t, int64(i*100), "user", "s", fmt.Sprintf("u%d", i), "user", said("yes"), said("yes"))
		if got, want := decoded(t, d, rec), []string{"conversation: yes\n\nyes"}; !slices.Equal(got, want) {
			t.Fatalf("time %d: archived %q, want %q", i, got, want)
		}
	}
}

func TestARepeatIsLookedForOnlyWithinTheWindow(t *testing.T) {
	for _, c := range []struct {
		apart int64
		held  bool
	}{{repeatWindow, true}, {repeatWindow + 1, false}} {
		d := ClaudeCode().Decoder("a.jsonl")
		decoded(t, d, recordAt(t, 50, "user", "s", "u1", "user", said("bump it")))
		got := decoded(t, d, recordAt(t, 50+c.apart, requestRecord, "s", "", "user", said("bump it")))
		if (len(got) == 0) != c.held {
			t.Errorf("%d bytes on, archived %q; held: want %v", c.apart, got, c.held)
		}
	}
}

// A record holding a typed command is archived as the command alone, so text
// beside it in that record is nowhere in the archive and a request that carries
// it is its only copy.
func TestTextDroppedBesideACommandIsKeptFromTheRequest(t *testing.T) {
	command := "<command-name>/ship</command-name><command-args>the build</command-args>"
	d := ClaudeCode().Decoder("a.jsonl")
	first := decoded(t, d, recordAt(t, 0, "user", "s", "u1", "user", said(command), said(reminder)))
	if want := []string{"conversation: /ship the build"}; !slices.Equal(first, want) {
		t.Fatalf("the command was archived as %q, want %q", first, want)
	}
	got := decoded(t, d, recordAt(t, 100, requestRecord, "s", "", "user", said(command), said(reminder)))
	if want := []string{"conversation: " + reminder}; !slices.Equal(got, want) {
		t.Errorf("the request was archived as %q, want %q", got, want)
	}
}

// The same loss, with the command in a request itself.
func TestTextDroppedBesideACommandInARequestIsKeptFromTheNext(t *testing.T) {
	command := "<command-args>the build</command-args>"
	d := ClaudeCode().Decoder("a.jsonl")
	first := decoded(t, d, recordAt(t, 0, requestRecord, "s", "", "user", said(command), said(reminder)))
	if want := []string{"conversation: the build"}; !slices.Equal(first, want) {
		t.Fatalf("the command was archived as %q, want %q", first, want)
	}
	got := decoded(t, d, recordAt(t, 100, requestRecord, "s", "", "user", said(reminder)))
	if want := []string{"conversation: " + reminder}; !slices.Equal(got, want) {
		t.Errorf("the reminder's only copy was archived as %q, want %q", got, want)
	}
}

// An assistant that quotes the command tags has typed no command, so all it
// said is archived, and all of it is held.
func TestAQuotedCommandDoesNotHideTheTextBesideIt(t *testing.T) {
	quote := "<command-args>the build</command-args>"
	d := ClaudeCode().Decoder("a.jsonl")
	first := decoded(t, d, recordAt(t, 0, "assistant", "s", "u1", "assistant", said(quote), said("is what you sent")))
	if want := []string{"conversation: " + quote + "\n\nis what you sent"}; !slices.Equal(first, want) {
		t.Fatalf("the reply was archived as %q, want %q", first, want)
	}
	if got := decoded(t, d, recordAt(t, 100, requestRecord, "s", "", "assistant", said("is what you sent"))); got != nil {
		t.Errorf("text the reply holds was archived again: %q", got)
	}
}

func TestARequestsOwnRepeatsAreKept(t *testing.T) {
	d := ClaudeCode().Decoder("a.jsonl")
	yes := func(at int64) jsonl.Record {
		return recordAt(t, at, requestRecord, "s", "", "user", said("yes"), said("yes"))
	}
	if got, want := decoded(t, d, yes(0)), []string{"conversation: yes\n\nyes"}; !slices.Equal(got, want) {
		t.Errorf("no earlier record holds it, and it was archived as %q, want %q", got, want)
	}
	if got := decoded(t, d, yes(100)); got != nil {
		t.Errorf("an earlier record holds both, and %q was archived", got)
	}
}

func TestWholeIsTheRecordAsAnEarlierVersionArchivedIt(t *testing.T) {
	d := ClaudeCode().Decoder("a.jsonl").(*claudeCodeDecoder)
	d.Turns(recordAt(t, 0, "assistant", "s", "u1", "assistant", said("reading it first")))
	if d.Whole() != nil {
		t.Errorf("nothing was left out, yet Whole is %q", textsOf(d.Whole()))
	}
	rec := recordAt(t, 100, requestRecord, "s", "", "assistant", said("reading it first"), ran("cat version.txt"))
	turns, _ := d.Turns(rec)
	if got, want := textsOf(turns), []string{"invocation: Bash cat version.txt"}; !slices.Equal(got, want) {
		t.Fatalf("archived %q, want %q", got, want)
	}
	untrimmed, _ := New().Strip(rec)
	if len(untrimmed) != 2 || !reflect.DeepEqual(d.Whole(), untrimmed) {
		t.Errorf("Whole is %q, want what is archived without trimming, %q", textsOf(d.Whole()), textsOf(untrimmed))
	}
}

// A transcript is read as it grows, each time from where the last read stopped.
// Shown the stretch before that point, a new decoder must make of the rest what
// one decoder reading the file through makes of it.
func TestAReadThatStartsPartWayDecodesAsOneThatDidNot(t *testing.T) {
	trimmed := 0
	for seed := range uint64(60) {
		rnd := rand.New(rand.NewPCG(seed, 3))
		recs := randomTranscript(t, rnd)
		through := ClaudeCode().Decoder("a.jsonl")
		var want [][]string
		for _, rec := range recs {
			want = append(want, decoded(t, through, rec))
			full, _ := New().Strip(rec)
			if len(strings.Join(textsOf(full), "")) > len(strings.Join(want[len(want)-1], "")) {
				trimmed++
			}
		}
		for cut := range recs {
			d := ClaudeCode().Decoder("a.jsonl").(*claudeCodeDecoder)
			for _, rec := range recs[:cut] {
				if rec.Offset >= recs[cut].Offset-d.Lookback() {
					d.Remember(rec)
				}
			}
			for i, rec := range recs[cut:] {
				if got := decoded(t, d, rec); !slices.Equal(got, want[cut+i]) {
					t.Fatalf("seed %d, read from record %d: record %d decoded to %q, want %q", seed, cut, cut+i, got, want[cut+i])
				}
			}
		}
	}
	if trimmed < 500 {
		t.Fatalf("only %d records were trimmed: the transcripts no longer repeat anything", trimmed)
	}
}

// randomTranscript draws from few enough texts that most repeat, over a file
// several windows long.
func randomTranscript(t *testing.T, rnd *rand.Rand) []jsonl.Record {
	var out []jsonl.Record
	offset := int64(0)
	for i := range 60 {
		var blocks []content
		for range 1 + rnd.IntN(3) {
			word := fmt.Sprintf("text %d", rnd.IntN(12))
			blocks = append(blocks, []content{said(word), ran(word), got(word)}[rnd.IntN(3)])
		}
		if rnd.IntN(8) == 0 {
			blocks = append(blocks, said("<command-name>/run</command-name><command-args>it</command-args>"))
		}
		typ, uuid := requestRecord, ""
		if rnd.IntN(2) == 0 {
			typ, uuid = "user", fmt.Sprintf("u%d", i)
		}
		out = append(out, recordAt(t, offset, typ, fmt.Sprintf("s%d", rnd.IntN(2)), uuid, "user", blocks...))
		offset += int64(1 + rnd.IntN(repeatWindow/4))
	}
	return out
}

// The record of what was seen is dropped as the window passes it, or a transcript
// of hundreds of megabytes would hold an entry for every block in it.
func TestWhatIsRememberedStaysBounded(t *testing.T) {
	var r recentBlocks
	const step = repeatWindow / 500
	most := 0
	for i := range int64(100_000) {
		r.note(block{text: uint64(i)}, i*step)
		most = max(most, len(r.at))
	}
	if most > 2048 {
		t.Errorf("held %d blocks at once with 500 in the window", most)
	}
	if last := int64(99_999); !r.has(block{text: uint64(last - 500)}, last*step) {
		t.Error("a block still inside the window was forgotten")
	}
}
