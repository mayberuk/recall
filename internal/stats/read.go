package stats

import (
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/jsonl"
	"github.com/mayberuk/recall/internal/schema"
)

// Session is one session found in an agent's store.
type Session struct {
	ID string
	// Files are its own transcripts. Compressed are copies this build cannot read.
	Files      []string
	Compressed []string
}

// File is one subagent's transcript.
type File struct{ Thread, Path string }

// Source is an agent's session store and record format, as stats reads them.
// internal/strip's providers implement it.
type Source interface {
	// Sessions lists the sessions whose id starts with prefix.
	Sessions(prefix string) ([]Session, error)
	Subagents(s Session) ([]File, error)
	// Stats feeds one record into c. thread is empty for the session's own file.
	Stats(rec jsonl.Record, thread string, c *Collector)
}

// Read streams a session's transcripts and reports on them.
func Read(src Source, s Session, agent schema.Agent) (Report, error) {
	c := NewCollector()
	records := 0
	for _, path := range s.Files {
		n, err := stream(path, func(rec jsonl.Record) { src.Stats(rec, "", c) })
		if err != nil {
			return Report{}, err
		}
		records += n
	}
	if records == 0 {
		if len(s.Compressed) > 0 {
			return Report{}, fperr.New(fperr.CorpusUnreadable,
				"session %s is stored compressed (%s), which recall cannot read", s.ID, s.Compressed[0])
		}
		return Report{}, fperr.New(fperr.CorpusUnreadable, "the transcript of session %s holds no readable record", s.ID)
	}

	subs, err := src.Subagents(s)
	if err != nil {
		return Report{}, err
	}
	for _, f := range subs {
		if _, err := stream(f.Path, func(rec jsonl.Record) { src.Stats(rec, f.Thread, c) }); err != nil {
			return Report{}, err
		}
	}
	return c.Report(s.ID, agent), nil
}

func stream(path string, each func(jsonl.Record)) (int, error) {
	r, err := jsonl.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = r.Close() }()
	n := 0
	for r.Next() {
		// A line that does not parse is a write still in progress.
		if rec, ok := r.Record(); ok {
			each(rec)
			n++
		}
	}
	return n, r.Err()
}
