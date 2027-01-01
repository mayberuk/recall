//go:build linux

// Package memory holds recall to the memory it is allowed: it runs the built
// binary over two generated archives, one four times the other, and reads each
// process's peak from the kernel. A search's peak may not follow the archive.
//
// Everything here is also asked of the last release that read whole archives,
// which must fail. A check that release passes would check nothing.
package memory

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// controlEnv names the git ref the checks must fail on.
const controlEnv = "RECALL_MEMORY_CONTROL"

const defaultControl = "v1.5.0"

const mb = 1 << 20

// The limits hold whatever the size of the archive. They are the ceilings the
// README states, and measurements come in below them.
const (
	searchLimit = 100 * mb
	broadLimit  = 256 * mb
	updateLimit = 128 * mb
	bulkLimit   = 512 * mb
	idleLimit   = 48 * mb

	// growthLimit is what three quarters of the larger archive may add to a
	// search's peak. The collector's timing moves the peak by a few megabytes
	// from run to run.
	growthLimit = 16 * mb
)

// Sizes of the two archives' text. The smaller is already past searchLimit, so
// that a reader of whole archives fails on it too.
const (
	smallText = 128 * mb
	largeText = 512 * mb
)

// rare is said in one turn of a few hundred and common in all of them. missing
// is one letter from a word the archive has, which sends a search on through
// every pass it can make.
const (
	rare    = "zebra"
	common  = "e"
	missing = "zebrq"

	// hidden is said nowhere until hideARecord writes it.
	hidden = " quokkaquokka "
)

type archive struct {
	projects, home string
	session        string
	transcript     string
}

// longMessage is the length of a message in one session out of four. Real ones
// reach 5.8 MB, and room for one on every worker is over searchLimit.
const longMessage = 8 * mb

// generate writes transcripts whose text is half conversation and half tool
// output, in sessions of 4 MB, some with a long message on top.
func generate(t *testing.T, text int) archive {
	t.Helper()
	dir := t.TempDir()
	a := archive{projects: filepath.Join(dir, "projects"), home: filepath.Join(dir, "home")}
	rnd := rand.New(rand.NewPCG(1, uint64(text)))
	filler := make([]byte, 256<<10)
	for i := range filler {
		if filler[i] = byte('a' + rnd.IntN(26)); rnd.IntN(6) == 0 {
			filler[i] = ' '
		}
	}
	words := func(n int) string {
		from := rnd.IntN(len(filler) - n)
		return string(filler[from : from+n])
	}
	const perSession, perTurn = 4 * mb, 8 << 10
	turn := 0
	for s := range text / perSession {
		a.session = fmt.Sprintf("%08x-0000-4000-8000-000000000000", s)
		a.transcript = filepath.Join(a.projects, fmt.Sprintf("-work-repo%d", s%8), a.session+".jsonl")
		if err := os.MkdirAll(filepath.Dir(a.transcript), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(a.transcript)
		if err != nil {
			t.Fatal(err)
		}
		w := bufio.NewWriter(f)
		for range perSession / perTurn / 2 {
			said := words(perTurn)
			if turn%300 == 0 {
				said += " " + rare
			}
			_, _ = w.WriteString(line(a.session, turn, "assistant", fmt.Sprintf(`{"type":"text","text":%q}`, said)))
			_, _ = w.WriteString(line(a.session, turn+1, "user", fmt.Sprintf(`{"type":"tool_result","content":%q}`, words(perTurn))))
			turn += 2
		}
		if s%4 == 0 {
			// In pieces: whatever this process holds counts towards every reading.
			before, after, _ := strings.Cut(line(a.session, turn, "assistant", `{"type":"text","text":"|"}`), "|")
			_, _ = w.WriteString(before)
			for range longMessage / perTurn {
				_, _ = w.WriteString(words(perTurn))
			}
			_, _ = w.WriteString(after)
			turn++
		}
		if err := errors.Join(w.Flush(), f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func line(session string, n int, role, block string) string {
	return fmt.Sprintf(`{"type":%q,"uuid":"%08x-1111-4111-8111-111111111111","timestamp":%q,"sessionId":%q,"cwd":"/work","message":{"role":%q,"content":[%s]}}`+"\n",
		role, n, time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC).Format("2006-01-02T15:04:05.000Z"), session, role, block)
}

func (a archive) env(home string) []string {
	return append(os.Environ(),
		"RECALL_HOME="+home, "CLAUDE_PROJECTS_DIR="+a.projects, "RECALL_AGENT=claude-code",
		"CODEX_HOME="+filepath.Join(home, "no-codex"),
		"T3CODE_HOME="+filepath.Join(home, "no-rucode"),
		"CLAUDE_CODE_SESSION_ID=", "CODEX_THREAD_ID=", "CODEX_SESSION_ID=", "GOMEMLIMIT=", "GOGC=", "NO_COLOR=1")
}

// peak runs one command to its end and returns the most memory it held.
func peak(t *testing.T, binary string, env []string, args ...string) int64 {
	t.Helper()
	// The child starts out sharing this process's memory, and the kernel counts
	// that towards the child's peak.
	if own := status(t, os.Getpid(), "VmHWM"); own > idleLimit {
		t.Fatalf("this test process has itself held %d MB, which every reading below would include", own/mb)
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	// Every command here has something to find. One that finds nothing may not have
	// read what it is measured on.
	if err := cmd.Run(); err != nil {
		t.Fatalf("recall %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return int64(cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss) << 10
}

func status(t *testing.T, pid int, field string) int64 {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, field+":"); ok {
			kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return kb << 10
		}
	}
	t.Fatalf("process %d reports no %s", pid, field)
	return 0
}

// idle starts a server, has it answer a query over everything, and returns the
// memory it settles at.
func idle(t *testing.T, binary string, env []string) int64 {
	t.Helper()
	cmd := exec.Command(binary, "mcp", "serve")
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = cmd.Wait()
	}()
	answers := bufio.NewReader(out)
	ask := func(id int, method string, params any) {
		msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := in.Write(append(msg, '\n')); err != nil {
			t.Fatal(err)
		}
		answer, err := answers.ReadString('\n')
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		var got struct {
			Error  any `json:"error"`
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(answer), &got); err != nil || got.Error != nil || got.Result.IsError {
			t.Fatalf("%s failed (%v): %.400s", method, err, answer)
		}
	}
	ask(1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "memory-test", "version": "0"},
	})
	if _, err := in.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		ask(2+i, "tools/call", map[string]any{"name": "recall_find", "arguments": map[string]any{
			"query": rare, "all": true, "results": true,
		}})
	}
	low := status(t, cmd.Process.Pid, "VmRSS")
	for deadline := time.Now().Add(6 * time.Second); low > idleLimit && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		low = min(low, status(t, cmd.Process.Pid, "VmRSS"))
	}
	return low
}

// check is one thing a binary is held to. measure returns what it took.
type check struct {
	name    string
	limit   int64
	measure func(t *testing.T, binary string) int64

	// passable marks what the control release also managed, at these sizes.
	passable bool
}

func checks(t *testing.T, small, large archive) []check {
	on := func(a archive, args ...string) func(*testing.T, string) int64 {
		return func(t *testing.T, binary string) int64 { return peak(t, binary, a.env(a.home), args...) }
	}
	growth := func(args ...string) func(*testing.T, string) int64 {
		return func(t *testing.T, binary string) int64 {
			return on(large, args...)(t, binary) - on(small, args...)(t, binary)
		}
	}
	find := []string{"find", rare, "--all", "--no-update"}
	turns := []string{"turns", rare, "--all", "--results", "--no-update"}
	typo := []string{"find", missing, "--all", "--no-update"}
	return []check{
		{name: "search", limit: searchLimit, measure: on(large, find...)},
		{name: "search, growth with the archive", limit: growthLimit, measure: growth(find...)},
		{name: "search of tool output", limit: searchLimit, measure: on(large, turns...)},
		{name: "search of tool output, growth with the archive", limit: growthLimit, measure: growth(turns...)},
		{name: "search for a misspelt word", limit: searchLimit, measure: on(large, typo...)},
		{name: "one session", limit: searchLimit, measure: on(large, "show", large.session, "--results", "--no-update")},
		{name: "search matching every turn", limit: broadLimit, measure: on(large, "find", common, "--all", "--results", "--no-update")},
		{name: "doctor", limit: bulkLimit, measure: on(large, "doctor")},
		{name: "server at rest", limit: idleLimit, measure: func(t *testing.T, binary string) int64 { return idle(t, binary, large.env(large.home)) }},
		{name: "first build", limit: bulkLimit, measure: func(t *testing.T, binary string) int64 {
			return peak(t, binary, large.env(t.TempDir()), "find", rare, "--all")
		}},
		// The control never rereads, so it has nothing to fail this with.
		{name: "reread after an upgrade", limit: bulkLimit, passable: true, measure: func(t *testing.T, binary string) int64 {
			forgetDecoder(t, large.home)
			hideARecord(t, large.transcript)
			took := peak(t, binary, large.env(large.home), "find", rare, "--all")
			// Finds nothing, and so fails, unless the transcript was read again.
			peak(t, binary, large.env(large.home), "find", hidden, "--all", "--exact", "--no-update")
			return took
		}},
		{name: "update after one transcript grew", limit: updateLimit, passable: true, measure: func(t *testing.T, binary string) int64 {
			f, err := os.OpenFile(large.transcript, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, werr := f.WriteString(line(large.session, int(time.Now().UnixNano()&0x7fffffff), "assistant", `{"type":"text","text":"one more"}`))
			if err := errors.Join(werr, f.Close()); err != nil {
				t.Fatal(err)
			}
			return peak(t, binary, large.env(large.home), "find", rare, "--all")
		}},
	}
}

// hideARecord overwrites the first record of a transcript with another one of
// the same length and keeps the file's time, a change only a read of the whole
// file can see.
func hideARecord(t *testing.T, path string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range [][2]string{{`"uuid":"`, "ffffffff"}, {`"text":"`, hidden}} {
		at := bytes.Index(data, []byte(field[0]))
		if at < 0 {
			t.Fatalf("no %s in %s", field[0], path)
		}
		copy(data[at+len(field[0]):], field[1])
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// forgetDecoder leaves the archive as a release with no decoder version wrote
// it, so that the next update reads every transcript again.
func forgetDecoder(t *testing.T, home string) {
	t.Helper()
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(home, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	raw, sums := read("meta.json"), read("checksums")
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if _, ok := meta["decoder"]; !ok {
		t.Fatal("the archive records no decoder version to forget")
	}
	delete(meta, "decoder")
	next, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	digest := func(b []byte) []byte { return fmt.Appendf(nil, "%x", sha256.Sum256(b)) }
	for name, data := range map[string][]byte{"meta.json": next, "checksums": bytes.Replace(sums, digest(raw), digest(next), 1)} {
		if err := os.WriteFile(filepath.Join(home, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemoryStaysWithinItsLimits(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 512 MB archive")
	}
	if raceEnabled {
		t.Skip("the detector's own memory is what this process would pass on to every reading")
	}
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	head := filepath.Join(bin, "recall-head")
	run(t, root, "go", "build", "-o", head, "./cmd/recall")
	control := buildControl(t, root, bin)

	small, large := generate(t, smallText), generate(t, largeText)
	for _, a := range []archive{small, large} {
		peak(t, head, a.env(a.home), "find", rare, "--all")
	}
	for _, c := range checks(t, small, large) {
		t.Run(c.name, func(t *testing.T) {
			got := c.measure(t, head)
			t.Logf("%d MB, limit %d MB", got/mb, c.limit/mb)
			if got > c.limit {
				t.Errorf("took %d MB, over the %d MB it is allowed", got/mb, c.limit/mb)
			}
			if c.passable {
				return
			}
			if control == "" {
				t.Skipf("%s is not in this checkout, so nothing shows that this check can fail", controlRef())
			}
			was := c.measure(t, control)
			t.Logf("%s: %d MB", controlRef(), was/mb)
			if was <= c.limit {
				t.Errorf("%s took %d MB and passes: the check does not tell the two apart", controlRef(), was/mb)
			}
		})
	}
}

func controlRef() string {
	if ref := os.Getenv(controlEnv); ref != "" {
		return ref
	}
	return defaultControl
}

// buildControl builds the control release from a worktree of its own, so that
// the tree under test is never touched. It returns nothing when a checkout
// without tags has no such ref.
func buildControl(t *testing.T, root, bin string) string {
	t.Helper()
	if exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", controlRef()+"^{commit}").Run() != nil {
		return ""
	}
	tree, binary := filepath.Join(bin, "tree"), filepath.Join(bin, "recall-control")
	run(t, root, "git", "worktree", "add", "--detach", "--quiet", tree, controlRef())
	defer run(t, root, "git", "worktree", "remove", "--force", tree)
	run(t, tree, "go", "build", "-o", binary, "./cmd/recall")
	return binary
}

func run(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}

func repoRoot() (string, error) {
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("cannot locate this test's own source")
	}
	return filepath.Abs(filepath.Join(filepath.Dir(self), "..", ".."))
}
