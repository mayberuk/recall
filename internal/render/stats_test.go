package render

import (
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/stats"
)

func TestSessionStatsSaysWhatIsMissing(t *testing.T) {
	failed := 0
	got := string(SessionStats(stats.Report{
		Session: "s", Agent: "codex",
		ToolCalls: stats.Calls{Total: 1500, Failed: &failed, Tools: []stats.Tool{{Name: "two\nlines", Calls: 1500, Failed: &failed}}},
		LargestOutputs: []stats.Output{
			{Chars: 1234567, CallID: "c1"},
		},
		Compactions: stats.Compactions{Count: 1, Events: []stats.Compaction{{}}},
	}, ""))

	want := "session s · codex\n" +
		"started, ended and duration: not recorded\n" +
		"models: not recorded\n" +
		"tool calls: 1,500 · 0 failed\n" +
		"  two lines 1,500\n" +
		"largest tool outputs (recall show s --results --turn <turn>):\n" +
		"  unknown tool · 1,234,567 chars · time not recorded · not in recall's archive (call c1)\n" +
		"tokens: not recorded\n" +
		"largest context of one request: not recorded\n" +
		"compactions: 1 · time not recorded (size before not recorded)\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestGroupedSeparatesThousands(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1000: "-1,000", -100: "-100"} {
		if got := grouped(n); got != want {
			t.Errorf("grouped(%d) = %s, want %s", n, got, want)
		}
	}
	if strings.Contains(figure(nil), "0") {
		t.Errorf("an unrecorded figure reads as a number: %s", figure(nil))
	}
}
