package main

import (
	"log"
	"os"
	"path/filepath"
	"testing"
)

const isolatedEnv = "RECALL_TEST_ISOLATED"

// The default search reads every agent with sessions on the machine, so a test
// that says nothing about Codex must not find the real store.
func TestMain(m *testing.M) {
	// A child of this binary inherits the environment its test chose.
	if os.Getenv(isolatedEnv) != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "recall-test-*")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.Setenv("CODEX_HOME", filepath.Join(dir, "no-codex")); err != nil {
		log.Fatal(err)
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
