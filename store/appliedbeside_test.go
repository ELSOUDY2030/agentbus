package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
)

// A command a turn handed over records nothing of the copy, so what it wrote is
// unrecorded, and the copy not settled nor empty, until the end of a turn that
// started after the command is known to have ended. A turn that ran beside it
// does not count, nor does the end control writes for a lost runner. A discard
// and a close take the copy back. A person's own line records its changes, as in
// 0.7.5, and so did a command of 0.7.5.
func TestAppliedKeepsACommandsWork(t *testing.T) {
	for name, c := range map[string]struct {
		does       string
		unrecorded []string
	}{
		"it runs":                                   {"t1 c+", []string{"c"}},
		"it ended":                                  {"t1 c+ c-", []string{"c"}},
		"a turn after it":                           {"t1 c+ c- t2", nil},
		"a turn beside it":                          {"t1 c+ t2 c-", []string{"c"}},
		"it ended while a turn ran":                 {"t1 c+ t2+ c- t2-", []string{"c"}},
		"it began and ended while a turn ran":       {"t1 t2+ c+ c- t2-", []string{"c"}},
		"it began while a turn ran, and went on":    {"t1 t2+ c+ t2- c-", []string{"c"}},
		"and another turn after":                    {"t1 c+ t2+ c- t2- t3", nil},
		"it was lost":                               {"t1 c+ c?", []string{"c"}},
		"it was lost, and turns after":              {"t1 c+ c? t2 t3", []string{"c"}},
		"it was lost, and a discard":                {"t1 c+ c? t2 discard", nil},
		"it was lost, a discard, and a turn after":  {"t1 c+ c? discard t2", nil},
		"it was lost, and a close":                  {"t1 c+ c? close", nil},
		"a second command after the turn after it":  {"t1 c+ c- t2 d+ d-", []string{"d"}},
		"a lost turn beside it, then a turn beside": {"t1 c+ t2+ t2? t3", []string{"c"}},
		"a person's line":                           {"t1 !+ !-", nil},
		"a command of 0.7.5":                        {"t1 c+ c- cchanged", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			n := 0
			put := func(e event.Event) {
				t.Helper()
				n++
				e.ID = "e" + strings.Repeat("i", n)
				if _, _, err := s.Append(e); err != nil {
					t.Fatal(err)
				}
			}
			yes := true
			put(event.Event{Kind: event.WorkspaceCreated, Workspace: "ws_1", Folder: "/f", Sandbox: &yes, Mode: ModeCopy})
			start := func(turn string) {
				e := event.Event{Kind: event.TurnStarted, Session: "s_" + turn, Turn: turn, Workspace: "ws_1"}
				switch turn {
				case "c", "d":
					e.Origin = &event.Origin{Kind: event.OriginAsked, Session: "s_t1", Turn: "t1"}
					e.Continuity = "none"
				case "!":
					e.Continuity = "none"
				}
				put(e)
			}
			ended := func(turn string, unsettled bool) {
				put(event.Event{Kind: event.RunEnded, Session: "s_" + turn, Turn: turn, Unsettled: unsettled})
			}
			changed := func(turn string) {
				put(event.Event{Kind: event.TurnChanged, Session: "s_" + turn, Turn: turn, Changeset: "cs_" + turn, Checkpoint: turn,
					Changes: &event.TurnChanges{Isolated: true, From: "base", To: turn, Count: 0}})
			}
			for _, what := range strings.Fields(c.does) {
				turn := strings.TrimRight(what, "+-?")
				switch {
				case what == "discard":
					put(event.Event{Kind: event.WorkspaceDiscarded, Workspace: "ws_1", Discarded: &event.Discarded{ResetTo: "base", DroppedTurns: []string{"t1", "t2", "c"}}})
				case what == "close":
					put(event.Event{Kind: event.WorkspaceClosed, Workspace: "ws_1"})
				case what == "cchanged":
					changed("c")
				case strings.HasSuffix(what, "+"):
					start(turn)
				case strings.HasSuffix(what, "?"):
					ended(turn, true)
				case strings.HasSuffix(what, "-"):
					ended(turn, false)
					if turn != "c" && turn != "d" {
						changed(turn)
					}
				default:
					start(turn)
					ended(turn, false)
					changed(turn)
				}
			}
			rec, err := s.Applied("ws_1")
			if err != nil {
				t.Fatal(err)
			}
			if len(rec.Unrecorded) != 0 || len(c.unrecorded) != 0 {
				if !reflect.DeepEqual(rec.Unrecorded, c.unrecorded) {
					t.Errorf("unrecorded: %v, want %v", rec.Unrecorded, c.unrecorded)
				}
			}
			// Every turn counted no changed file, so nothing but the command's
			// work keeps the copy from being called empty.
			if rec.NothingToApply() != (len(c.unrecorded) == 0) {
				t.Errorf("nothing to apply: %v with %v unrecorded", rec.NothingToApply(), rec.Unrecorded)
			}
			// Applied up to its last turn, it is settled when nothing is unrecorded.
			if head := rec.Head(); head != "" {
				put(event.Event{Kind: event.WorkspaceApplied, Workspace: "ws_1", Turn: head, Applied: &event.Applied{Result: "applied", To: "cs_" + head}})
				if rec, err = s.Applied("ws_1"); err != nil {
					t.Fatal(err)
				}
			}
			if rec.Settled() != (len(c.unrecorded) == 0) {
				t.Errorf("settled: %v with %v unrecorded", rec.Settled(), rec.Unrecorded)
			}
		})
	}
}
