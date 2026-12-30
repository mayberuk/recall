package strip

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

// envExtraDirs lists session stores read besides the main one: a PATH-style
// list whose entries may be globs and may start with "~/".
const envExtraDirs = "RECALL_CLAUDE_EXTRA_DIRS"

// ExtraRoots is every directory RECALL_CLAUDE_EXTRA_DIRS matches, links
// resolved: each real one once, and Root's own not at all. A path it is refused
// is kept, so that reading it fails aloud.
func (p *ClaudeCodeProvider) ExtraRoots() []string {
	root, err := p.Root()
	if err != nil {
		return nil
	}
	seen := map[string]bool{realDir(root): true}
	var out []string
	for _, pattern := range filepath.SplitList(os.Getenv(envExtraDirs)) {
		if rest, ok := strings.CutPrefix(pattern, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				continue
			}
			pattern = filepath.Join(home, rest)
		}
		for _, dir := range matches(pattern) {
			real := realDir(dir)
			info, err := os.Stat(real)
			if absent(err) || err == nil && !info.IsDir() || seen[real] {
				continue
			}
			seen[real] = true
			out = append(out, real)
		}
	}
	slices.Sort(out)
	return out
}

// matches is filepath.Glob that also returns a path it was refused, which Glob
// drops as if it were not there.
func matches(pattern string) []string {
	if !strings.ContainsAny(pattern, "*?[") {
		if _, err := os.Stat(pattern); absent(err) {
			return nil
		}
		return []string{pattern}
	}
	parent, name := filepath.Split(pattern)
	var out []string
	for _, dir := range matches(filepath.Clean(parent)) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if !absent(err) {
				out = append(out, dir)
			}
			continue
		}
		for _, e := range entries {
			// A malformed pattern matches nothing, as a missing directory does.
			if ok, _ := filepath.Match(name, e.Name()); ok {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
	}
	return out
}

func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func realDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// IsDocument reports whether rel is output Claude Code moved out of a
// transcript: <project>/<session>/tool-results/<name>. It is deleted with the
// session, and the transcript keeps only its first 2 KB. Images hold no text.
func (p *ClaudeCodeProvider) IsDocument(rel string) bool {
	parts := strings.Split(rel, "/")
	if len(parts) < 4 || parts[2] != "tool-results" {
		return false
	}
	switch path.Ext(rel) {
	case ".txt", ".md", ".json":
		return true
	}
	return false
}

// documentChunk bounds one turn: a single output reaches 64 MB.
const documentChunk = 256 << 10

// headRecords is how far into a transcript its directory is looked for.
const headRecords = 200

// Document reads one moved output as tool-result turns of its session.
func (p *ClaudeCodeProvider) Document(root, rel string, emit func(schema.Turn) bool) error {
	file := filepath.Join(root, filepath.FromSlash(rel))
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}

	parts := strings.Split(rel, "/")
	turn := schema.Turn{
		Session: parts[1],
		TS:      info.ModTime().UTC().Format("2006-01-02T15:04:05.000Z"),
		Tier:    schema.TierResult,
		Author:  schema.AuthorSystem,
	}
	turn.CWD, turn.Branch = sessionPlace(filepath.Join(root, parts[0], parts[1]+".jsonl"))

	name := path.Base(rel)
	r := bufio.NewReaderSize(f, documentChunk)
	for n := 0; ; n++ {
		chunk, err := r.Peek(documentChunk)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(chunk) == 0 {
			return nil
		}
		size := len(chunk)
		if size == documentChunk {
			size = cut(chunk)
		}
		text := strings.ToValidUTF8(string(chunk[:size]), "\uFFFD")
		if _, err := r.Discard(size); err != nil {
			return err
		}
		// Keyed by content too: a file caught half-written is added again whole.
		sum := sha256.Sum256([]byte(text))
		turn.UUID = "tool-result-" + name + "-" + strconv.Itoa(n) + "-" + hex.EncodeToString(sum[:6])
		turn.Text = text
		if !emit(turn) {
			return nil
		}
	}
}

// cut is where to end a full chunk: after its last line, else before the rune it
// would split.
func cut(b []byte) int {
	for i := len(b) - 1; i > len(b)/2; i-- {
		if b[i] == '\n' {
			return i + 1
		}
	}
	for i := len(b) - 1; i > len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			return i
		}
	}
	return len(b)
}

// sessionPlace is the directory and branch a session ran in, both empty when its
// transcript is gone or does not say.
func sessionPlace(transcript string) (cwd, branch string) {
	r, err := jsonl.OpenAt(transcript, 0)
	if err != nil {
		return "", ""
	}
	defer func() { _ = r.Close() }()
	for n := 0; n < headRecords && r.Next(); n++ {
		rec, ok := r.Record()
		if !ok {
			continue
		}
		if h := rec.Header(); workingDir(h) != "" {
			return workingDir(h), h.GitBranch
		}
	}
	return "", ""
}
