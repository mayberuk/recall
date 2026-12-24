package strip

import (
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/schema"
)

// Codex records an exec call and its output as a custom tool's, and repeats the
// output in an item_completed event.
func TestACodexCustomToolCallAndItsOutputAreKeptOnce(t *testing.T) {
	record := func(typ, payload string) string {
		return `{"type":"` + typ + `","timestamp":"2026-12-20T10:00:00.000Z","payload":` + payload + `}`
	}
	dec := Codex().Decoder("2026/12/20/rollout-2026-12-20T10-00-00-0198f0e4-1c2b-7a3d-9f10-5b6c7d8e9f00.jsonl")
	var got []schema.Turn
	for _, line := range []string{
		record("response_item", `{"type":"custom_tool_call","name":"exec","call_id":"call_1","input":"cat secret-script"}`),
		record("response_item", `{"type":"custom_tool_call_output","call_id":"call_1","output":"plain output"}`),
		record("response_item", `{"type":"custom_tool_call_output","call_id":"call_2","output":[`+
			`{"type":"input_text","text":"first block"},{"type":"input_image","image_url":"data:QUJD"},{"type":"input_text","text":"second block"}]}`),
		record("response_item", `{"type":"custom_tool_call_output","call_id":"call_3","output":[{"type":"input_image","image_url":"data:QUJD"}]}`),
		record("event_msg", `{"type":"item_completed","item":{"type":"CommandExecution","aggregated_output":"plain output"}}`),
	} {
		turns, _ := dec.Turns(parseLine(t, line))
		got = append(got, turns...)
	}

	var said []string
	for _, turn := range got {
		said = append(said, string(turn.Tier)+" "+string(turn.Author)+": "+turn.Text)
	}
	// The call's input is left out, as a function call's arguments are.
	want := []string{
		"invocation assistant: exec call_1",
		"result system: plain output",
		"result system: first block\n\nsecond block",
	}
	if strings.Join(said, "|") != strings.Join(want, "|") {
		t.Errorf("got %q\nwant %q", said, want)
	}
}
