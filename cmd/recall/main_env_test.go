package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/rucode"
	"github.com/mayberuk/recall/internal/strip"
)

const isolatedEnv = "RECALL_TEST_ISOLATED"

// testStores holds every store a test can reach without naming its own, and
// callerHome is where the go command finds its module cache.
var testStores, callerHome string

// No test may read a real session store or RuCode database, or write the real
// archive, so each place
// one is looked for points into a throwaway folder, HOME last among them. No
// test finds the host's t3 either: one that needs a t3 installs a fake.
func TestMain(m *testing.M) {
	findT3 = func() (string, bool) { return "", false }
	// A child of this binary inherits the environment its test chose.
	if os.Getenv(isolatedEnv) != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "recall-test-*")
	if err != nil {
		log.Fatal(err)
	}
	testStores, callerHome = dir, os.Getenv("HOME")
	for name, sub := range map[string]string{
		"RECALL_HOME":         "archive",
		"XDG_DATA_HOME":       "data",
		"CLAUDE_PROJECTS_DIR": "projects",
		"CODEX_HOME":          "no-codex",
		"T3CODE_HOME":         "no-rucode",
		"HOME":                "home",
	} {
		if err := os.Setenv(name, filepath.Join(dir, sub)); err != nil {
			log.Fatal(err)
		}
	}
	for _, k := range []string{"RECALL_AGENT", "RECALL_CLAUDE_EXTRA_DIRS"} {
		if err := os.Unsetenv(k); err != nil {
			log.Fatal(err)
		}
	}
	for _, k := range callerEnv {
		if err := os.Unsetenv(k); err != nil {
			log.Fatal(err)
		}
	}
	if err := os.Setenv(isolatedEnv, "1"); err != nil {
		log.Fatal(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestATestThatNamesNoStoreReachesNoRealOne(t *testing.T) {
	if testStores == "" {
		t.Skip("a child of the test binary")
	}
	dir, err := archive.Dir()
	if err != nil {
		t.Fatal(err)
	}
	projects, err := strip.ClaudeCode().Root()
	if err != nil {
		t.Fatal(err)
	}
	rollouts, err := strip.Codex().Root()
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{dir, projects, rollouts, rucode.DefaultPath(), os.Getenv("HOME")} {
		if !strings.HasPrefix(got, testStores+string(filepath.Separator)) {
			t.Errorf("%s is outside the tests' own folder %s", got, testStores)
		}
	}
}
