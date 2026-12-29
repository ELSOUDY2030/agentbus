package queue

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/staysup/agentbus/event"
)

// Adapted from Ahmed El Nashar's two reported cases in #262. These queue
// checks use the real record and a controlled clock; the process-level
// reproduction verifies the files a runner preserves or resets.
func TestUnrecordedWorkPreventsPutAwayAndNeedsDiscard(t *testing.T) {
	for name, changes := range map[string]*event.TurnChanges{
		"unreadable checkpoint": {Error: "the workspace could not be read at the end"},
		"refused upload":        {Isolated: true, From: "cp1", To: "cp2", Count: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPutAwayRig(t, Result{Changeset: hexOf('1'), Checkpoint: "cp1"})
			st, err := r.st.Applied(r.ws)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.q.RegisterRecordOn(DefaultTeam, "workspace.applied", Action{Queue: KindPutAway}, "test/applied", 0); err != nil {
				t.Fatal(err)
			}
			for _, e := range []event.Event{
				{ID: "start_t2", Kind: event.TurnStarted, Session: string(r.ws), Workspace: string(r.ws), Turn: "t2"},
				{ID: "changed_t2", Kind: event.TurnChanged, Session: string(r.ws), Turn: "t2", Changes: changes},
				{ID: "apply_t1", Kind: event.WorkspaceApplied, Workspace: string(r.ws), Turn: st.Head(),
					Applied: &event.Applied{Result: "applied", To: hexOf('1'), Turns: []string{st.Head()}}},
			} {
				e.Time = r.c.now()
				if _, _, err := r.st.Append(e); err != nil {
					t.Fatal(err)
				}
			}
			if n, err := r.fire(); err != nil || n != 1 {
				t.Fatalf("put-away queued: %d, %v", n, err)
			}
			var id string
			if err := r.q.db.QueryRow(`SELECT id FROM jobs WHERE kind = 'put_away'`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			r.c.add(quiet)
			r.takeNone(t)
			kept(t, r.q, id, KeptUnrecorded)

			// Discard now queues the real reset to the last applied checkpoint.
			// Refresh the runner's presence after advancing the quiet clock.
			if _, err := r.q.RunnerBeat(r.rn.ID, Beat{}); err != nil {
				t.Fatal(err)
			}
			d, created, err := r.q.Discard(DefaultTeam, r.ws, conA, nil)
			if err != nil || !created || d.Spec.Restore != "cp1" {
				t.Fatalf("discard was not a real reset: %+v, created %v, %v", d.Spec, created, err)
			}
			if dropped, err := r.q.DroppedTurns(DefaultTeam, r.ws); err != nil || !reflect.DeepEqual(dropped, []string{"t2"}) {
				t.Fatalf("dropped turns %v, %v", dropped, err)
			}
			j, a := take(t, r.q, r.rn)
			if j.ID != d.ID {
				t.Fatalf("took %s, want discard %s", j.ID, d.ID)
			}
			if _, _, err := r.q.Start(r.rn.ID, a.ID, a.Number, lease); err != nil {
				t.Fatal(err)
			}
			if err := r.q.MarkDiscarded(DefaultTeam, d.ID, []string{"t2"}); err != nil {
				t.Fatal(err)
			}
			if _, err := r.q.End(r.rn.ID, a.ID, a.Number, Finish{Status: Finished}); err != nil {
				t.Fatal(err)
			}
			r.record(t)
			if _, _, err := r.q.Discard(DefaultTeam, r.ws, conA, nil); !errors.Is(err, ErrAllApplied) {
				t.Fatalf("after the real reset, another discard: %v", err)
			}
			if n, err := r.fire(); err != nil || n != 1 {
				t.Fatalf("discard did not queue cleanup: %d, %v", n, err)
			}
			r.c.add(quiet)
			if j, _ := take(t, r.q, r.rn); j.Kind != KindPutAway {
				t.Fatalf("settled copy was not put away: %s", j.Kind)
			}
		})
	}
}

func TestForkPutAwayNeedsItsWorkRecorded(t *testing.T) {
	r := newPutAwayRig(t, Result{Changeset: hexOf('1'), Checkpoint: "cp1"})
	check := func(want string) {
		t.Helper()
		tx, err := r.q.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		why, err := r.q.putAwayWhy(tx, DefaultTeam, "put-away", r.ws, true, false, &Because{Seq: r.st.Last()})
		if rollback := tx.Rollback(); rollback != nil {
			t.Fatal(rollback)
		}
		if err != nil || why != want {
			t.Fatalf("fork cleanup: %q, %v; want %q", why, err, want)
		}
	}
	// A fork's recorded work need not be applied, as before.
	check("")
	for _, e := range []event.Event{
		{ID: "s2", Kind: event.TurnStarted, Session: string(r.ws), Workspace: string(r.ws), Turn: "t2"},
		{ID: "c2", Kind: event.TurnChanged, Session: string(r.ws), Turn: "t2",
			Changes: &event.TurnChanges{Error: "the workspace could not be read at the end"}},
	} {
		e.Time = r.c.now()
		if _, _, err := r.st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	check(KeptUnrecorded)
}

// A copy is not put away after a command until a turn that started after it has
// recorded the copy. A lost command keeps it until a discard, though turns
// follow, and the reason says what to do.
func TestACommandKeepsTheCopy(t *testing.T) {
	r := newPutAwayRig(t, Result{Changeset: hexOf('1'), Checkpoint: "cp1"})
	n := 0
	put := func(e event.Event) {
		t.Helper()
		n++
		e.ID, e.Time = fmt.Sprintf("e_%d", n), r.c.now()
		if e.Kind != event.WorkspaceApplied && e.Kind != event.WorkspaceDiscarded {
			e.Session = "s_" + e.Turn
		}
		if _, _, err := r.st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	command := func(turn string, lost bool) {
		put(event.Event{Kind: event.TurnStarted, Workspace: string(r.ws), Turn: turn, Continuity: "none",
			Origin: &event.Origin{Kind: event.OriginAsked, Session: string(r.ws), Turn: "t_1"}})
		put(event.Event{Kind: event.RunEnded, Turn: turn, Unsettled: lost})
	}
	turnApplied := func(turn string) {
		put(event.Event{Kind: event.TurnStarted, Workspace: string(r.ws), Turn: turn})
		put(event.Event{Kind: event.TurnChanged, Turn: turn, Changeset: hexOf('2'), Checkpoint: turn})
		put(event.Event{Kind: event.WorkspaceApplied, Workspace: string(r.ws), Turn: turn, Applied: &event.Applied{Result: "applied", To: hexOf('2')}})
	}
	check := func(when, want string) {
		t.Helper()
		for _, asked := range []bool{false, true} {
			tx, err := r.q.db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			why, err := r.q.putAwayWhy(tx, DefaultTeam, "put-away", r.ws, false, asked, &Because{Seq: r.st.Last()})
			_ = tx.Rollback()
			if err != nil || why != want {
				t.Errorf("%s, asked %v: kept for %q (%v), want %q", when, asked, why, err, want)
			}
		}
	}
	yes := true
	if _, _, err := r.st.Append(event.Event{ID: "e_made", Kind: event.WorkspaceCreated, Workspace: string(r.ws), FolderRef: string(refX), Sandbox: &yes}); err != nil {
		t.Fatal(err)
	}
	turnApplied("t_2")
	check("before any command", "")
	command("t_c", false)
	check("after a command", KeptUnrecorded)
	turnApplied("t_3")
	check("after the next turn", "")
	command("t_lost", true)
	turnApplied("t_4")
	turnApplied("t_5")
	check("after a lost command and turns", KeptUnrecorded)
	put(event.Event{Kind: event.WorkspaceDiscarded, Workspace: string(r.ws), Discarded: &event.Discarded{ResetTo: hexOf('2')}})
	check("after a discard", "")
}
