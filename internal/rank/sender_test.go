package rank_test

import (
	"testing"

	"github.com/mayberuk/recall/internal/rank"
	"github.com/mayberuk/recall/internal/schema"
)

func TestAMessageOfUnknownSenderRanksAsTheUsersOwn(t *testing.T) {
	score := func(a schema.Author) float64 { return rank.Signal(2, a, schema.MatchWord, 200) }
	if score(schema.AuthorUnknown) != score(schema.AuthorHuman) {
		t.Errorf("unknown scores %v, human %v", score(schema.AuthorUnknown), score(schema.AuthorHuman))
	}
	if score(schema.AuthorSystem) >= score(schema.AuthorUnknown) {
		t.Errorf("a system message scores %v, not below unknown's %v", score(schema.AuthorSystem), score(schema.AuthorUnknown))
	}
}
