package scan

import (
	"testing"

	"github.com/mayberuk/recall/internal/hit"
	"github.com/mayberuk/recall/internal/schema"
)

// searchOnly is the bit a ranked search records for one turn of text.
func searchOnly(t *testing.T, tier schema.Tier, text, query string) bool {
	t.Helper()
	turns := []schema.Turn{{Session: "s", UUID: "u", Tier: tier, Text: text}}
	_, set, err := SearchSource(Slice(turns), Query{Text: query, Tiers: []schema.Tier{tier}})
	if err != nil {
		t.Fatal(err)
	}
	if set.Len() != 1 {
		t.Fatalf("%q: matched %d turns, want 1", text, set.Len())
	}
	only := false
	set.Each(func(_ hit.Ref, r *hit.Record) { only = r.SearchOnly() })
	return only
}

func TestAToolCallThatOnlySearchedForTheQueryIsMarked(t *testing.T) {
	for _, text := range []string{
		`Bash rg frobnicate src`,
		`Bash grep -rn "frobnicate" .`,
		`Bash egrep 'a|frobnicate' notes`,
		`Bash /usr/bin/grep frobnicate notes`,
		`Bash ag frobnicate`,
		`Bash ack frobnicate`,
		`Bash ast-grep -p frobnicate`,
		`Bash git grep frobnicate`,
		`Bash git -C repo grep frobnicate`,
		`Bash git log -S frobnicate --oneline`,
		`Bash git log -Gfrobnicate`,
		`Bash git log --all --grep=frobnicate`,
		`Bash find . -name '*frobnicate*'`,
		`Bash find . -iname frobnicate`,
		`Bash recall turns frobnicate --tools`,
		`Bash cd /srv/app && rg frobnicate`,
		`Bash history | grep frobnicate`,
		`Bash FOO=1 timeout 5 rg frobnicate`,
		`Bash ls | xargs -0 grep frobnicate`,
		"Bash cd /srv\nrg frobnicate",
		"Bash rg frobnicate \\\n  src",
		"Bash rg frobnicate\nGrep frobnicate",
		`Grep frobnicate`,
		`Glob **/frobnicate*`,
		`mcp__code__grep_search frobnicate`,
		"Bash # don't forget\nrg frobnicate",
	} {
		if !searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q searched for the query and is not marked", text)
		}
	}
}

func TestAToolCallThatRanTheQueryIsNotMarked(t *testing.T) {
	for _, text := range []string{
		`Bash frobnicate --prod`,
		`Bash frobnicate | grep url`,
		`Bash frobnicate && rg other`,
		`Bash rg other; frobnicate`,
		`Bash echo frobnicate`,
		`Bash git log frobnicate`,
		`Bash git commit -m "rg frobnicate"`,
		`Bash find . -newer frobnicate`,
		"Bash rg frobnicate\nfrobnicate --now",
		"Bash rg frobnicate\nBash frobnicate",
		"Bash rg other\nRead /srv/frobnicate.md",
		`Read /srv/frobnicate.md`,
		"Bash cat <<'EOF' > notes\nrg frobnicate\nEOF",
		"Bash rg frobnicate 'unterminated",
		`Bash x="$(frobnicate)"; grep url log`,
	} {
		if searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q ran the query and is marked as a search", text)
		}
	}
}

func TestOnlyToolCallsAreMarked(t *testing.T) {
	if searchOnly(t, schema.TierConversation, `Bash rg frobnicate`, "frobnicate") {
		t.Error("a turn of prose is marked as a search")
	}
}

func TestASeparatorWhileAHeredocIsPendingLeavesTheLineUnmarked(t *testing.T) {
	for _, text := range []string{
		"Bash rg other <<EOF; frobnicate\nbody\nEOF",
		"Bash rg other <<EOF && frobnicate\nbody\nEOF",
		"Bash rg other <<'EOF' | frobnicate\nbody\nEOF",
		"Bash rg frobnicate; cat <<EOF; frobnicate\nbody\nEOF",
	} {
		if searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q ran the query and is marked as a search", text)
		}
	}
}

func TestASubstitutionInDoubleQuotesIsNotASearch(t *testing.T) {
	for _, text := range []string{
		`Bash grep "$(frobnicate)" logs`,
		`Bash grep "x $(frobnicate --all) y" logs`,
		"Bash grep \"`frobnicate`\" logs",
		`Bash git grep "$(frobnicate)"`,
		`Bash rg $(frobnicate) logs`,
	} {
		if searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q ran the query and is marked as a search", text)
		}
	}
	if text := `Bash rg 'a$(frobnicate)' logs`; !searchOnly(t, schema.TierInvocation, text, "frobnicate") {
		t.Errorf("%q searched for the query and is not marked", text)
	}
}

func TestFindThatRunsACommandIsASearchOnlyIfTheCommandIs(t *testing.T) {
	for _, text := range []string{
		`Bash find . -name '*.go' -exec frobnicate {} \;`,
		`Bash find . -name '*.go' -execdir frobnicate {} +`,
		`Bash find . -name '*.go' -ok frobnicate {} \;`,
		`Bash find . -name '*.go' -okdir frobnicate {} ';'`,
		`Bash find . -name '*.go' -exec grep x {} \; -exec frobnicate {} \;`,
	} {
		if searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q ran the query and is marked as a search", text)
		}
	}
	for _, text := range []string{
		`Bash find . -name '*.go' -exec grep frobnicate {} \;`,
		`Bash find . -name '*.go' -exec grep -l frobnicate {} +`,
	} {
		if !searchOnly(t, schema.TierInvocation, text, "frobnicate") {
			t.Errorf("%q searched for the query and is not marked", text)
		}
	}
}
