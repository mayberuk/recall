//go:build linux && !race

// The race detector keeps a shadow of everything ever allocated, which no reset
// gives back.

package bench

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

const grown = 256 << 20

func grow() []byte {
	held := make([]byte, grown)
	for i := 0; i < len(held); i += 4096 {
		held[i] = 1
	}
	return held
}

func childPeak(t *testing.T) int64 {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return peakBytes(cmd.ProcessState)
}

func TestAResetPeakDoesNotReachAChild(t *testing.T) {
	runtime.KeepAlive(grow())
	if got := childPeak(t); got < grown {
		t.Fatalf("a child reports %d MB: its parent's peak no longer reaches it, so this proves nothing", got>>20)
	}
	if err := resetPeak(); err != nil {
		t.Fatal(err)
	}
	if got := childPeak(t); got > grown/2 {
		t.Errorf("true(1) reports %d MB after its parent let go of %d MB", got>>20, grown>>20)
	}
}

func TestAScenarioIsRefusedWhileItsParentIsLarge(t *testing.T) {
	held := grow()
	_, err := Scenario{Name: "small", Dir: t.TempDir()}.Run("true", os.Environ())
	runtime.KeepAlive(held)
	if err == nil || !strings.Contains(err.Error(), "which every peak below would include") {
		t.Errorf("Run while holding %d MB returned %v, want a refusal", grown>>20, err)
	}
}
