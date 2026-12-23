package archive

import (
	"testing"
	"unsafe"

	"github.com/mayberuk/recall/internal/schema"
)

// TestDecodedFieldsPointIntoTheBuffer states the premise behind copying whatever
// is kept of a turn: its fields are views of a buffer about to be read into again.
func TestDecodedFieldsPointIntoTheBuffer(t *testing.T) {
	want := entry{Turn: schema.Turn{
		Session: "s1",
		UUID:    "u1",
		TS:      "2026-01-01T00:00:00Z",
		Tier:    schema.TierConversation,
		Author:  schema.AuthorHuman,
		Agent:   "",
		Repo:    "example/repo",
		Branch:  "main",
		CWD:     "/checkout",
		Text:    "the quick brown fox",
	}}
	blob := appendEntry(nil, &want)
	f := frames{b: blob}
	var got entry
	if !f.entry(&got) {
		t.Fatal("the entry did not decode")
	}
	if got != want {
		t.Fatalf("decoded %+v, want %+v", got, want)
	}

	base := uintptr(unsafe.Pointer(unsafe.SliceData(blob)))
	end := base + uintptr(len(blob))
	for _, field := range []struct {
		name  string
		value string
	}{
		{"Session", got.Session},
		{"UUID", got.UUID},
		{"TS", got.TS},
		{"Tier", string(got.Tier)},
		{"Author", string(got.Author)},
		{"Repo", got.Repo},
		{"Branch", got.Branch},
		{"CWD", got.CWD},
		{"Text", got.Text},
	} {
		at := uintptr(unsafe.Pointer(unsafe.StringData(field.value)))
		if at < base || at >= end {
			t.Errorf("%s was copied out of the tier buffer; the decode is no longer zero-copy, "+
				"so every copy its readers make is now made twice",
				field.name)
		}
	}

	// An empty field cannot be a view: there is no byte to point at, and at the
	// end of the buffer there is no address to form either.
	if got.Agent != "" {
		t.Fatalf("Agent decoded as %q, want empty", got.Agent)
	}
}
