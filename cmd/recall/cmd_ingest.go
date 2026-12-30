package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mayberuk/recall/internal/archive"
	"github.com/mayberuk/recall/internal/fperr"
	"github.com/mayberuk/recall/internal/render"
	"github.com/mayberuk/recall/internal/repo"
	"github.com/mayberuk/recall/internal/schema"
)

type ingestView struct {
	Verb       string        `json:"verb"`
	OK         bool          `json:"ok"`
	Stores     []ingestStore `json:"stores"`
	Vanished   []string      `json:"vanished,omitempty"`
	Unreadable []string      `json:"unreadable,omitempty"`
}

type ingestStore struct {
	Agent   schema.Agent     `json:"agent"`
	Folders []archive.Folder `json:"folders"`
}

type ingestCmd struct {
	fs *flag.FlagSet
	g  *Globals
}

func newIngestCmd() *ingestCmd {
	c := &ingestCmd{fs: newFlags("ingest"), g: NewGlobals()}
	c.g.Bind(c.fs)
	return c
}

func init() {
	Register("ingest", func(args []string) error { return ingest(args, os.Stdout) })
	Describe("ingest", "", "take every session into the archive now, and count each folder",
		newIngestCmd().fs,
		"recall ingest",
		"recall ingest --json")
}

func ingest(args []string, out io.Writer) error {
	cmd := newIngestCmd()
	words, err := parseArgs(cmd.fs, args)
	if err != nil {
		return err
	}
	if err := cmd.g.Check(); err != nil {
		return err
	}
	if len(words) > 0 {
		return fperr.New(fperr.ArgError, "ingest takes no arguments, got %q", words[0])
	}

	sel, err := archive.Select()
	if err != nil {
		return err
	}
	group, err := archive.OpenGroup(sel, archive.Options{Resolve: repo.New().Repo})
	if err != nil {
		return err
	}
	res, err := group.Update()
	if err != nil {
		return err
	}

	view := ingestView{Verb: "ingest", OK: true}
	// Update leaves a store it could not read out of both lists alike.
	for i, store := range group.Stores() {
		r := res.Stores[i]
		view.Stores = append(view.Stores, ingestStore{Agent: store.Agent(), Folders: r.Folders})
		view.Vanished = append(view.Vanished, r.Vanished...)
		view.Unreadable = append(view.Unreadable, r.Unreadable...)
		for _, f := range r.Folders {
			view.OK = view.OK && f.Complete()
		}
	}
	for _, f := range group.Failed() {
		view.Unreadable = append(view.Unreadable, f.Err.Error())
	}
	view.OK = view.OK && len(view.Vanished) == 0 && len(view.Unreadable) == 0

	if err := emit(out, cmd.g, view.text(), view); err != nil {
		return err
	}
	if !view.OK {
		return fperr.New(fperr.SourceVanished, "not every session file was taken in: %d gone, %d unreadable",
			len(view.Vanished), len(view.Unreadable))
	}
	return nil
}

func (v ingestView) text() []byte {
	var b strings.Builder
	for _, s := range v.Stores {
		for _, f := range s.Folders {
			fmt.Fprintf(&b, "%s %s\n  chats %d/%d  helpers %d/%d  tool outputs %d/%d\n",
				s.Agent, f.Path, f.ChatsIn, f.Chats, f.HelpersIn, f.Helpers, f.OutputsIn, f.Outputs)
		}
	}
	for _, rel := range v.Vanished {
		fmt.Fprintf(&b, "gone before it was read: %s\n", rel)
	}
	for _, rel := range v.Unreadable {
		fmt.Fprintf(&b, "unreadable: %s\n", rel)
	}
	b.WriteString("── archived/on disk\n")
	return []byte(b.String())
}

// JSONL is one line per folder.
func (v ingestView) JSONL() ([]byte, error) {
	var out []byte
	for _, s := range v.Stores {
		for _, f := range s.Folders {
			line, err := render.JSON(struct {
				Agent schema.Agent `json:"agent"`
				archive.Folder
			}{s.Agent, f})
			if err != nil {
				return nil, err
			}
			out = append(out, line...)
		}
	}
	return out, nil
}
