package applied

import (
	"slices"
	"testing"
)

// Every order in which up to two commands start, write and end and two turns
// start, take their end's snapshot and record it, against a plain model of the copy: which writes there are,
// and which of them a recorded snapshot holds. One command may be lost: control says
// it ended, which the fold is not told, and it may still write. Turns follow one
// another, as the lane has them, and each is applied right after its record or a
// few steps later. The fold never says settled while the copy holds a write no
// record does, and says so again after a later turn, when every command really
// ended.
func TestSettledInEveryOrder(t *testing.T) {
	const (
		start = iota
		snap
		write
		end
		lost
	)
	type step struct {
		who  string
		what int
	}
	run := func(order []step, delay int, really bool) {
		t.Helper()
		var f Fold
		writes, snapped, held := 0, 0, 0
		due := map[int][]string{}
		record := func(turn string, i int) {
			held = snapped
			f.Changed(turn, "cs_"+turn, turn)
			due[i+delay] = append(due[i+delay], turn)
		}
		check := func(i int) {
			for _, turn := range due[i] {
				s := f.State()
				a := s.Against()
				f.Applied(turn, "cs_"+turn, true, &a)
			}
			if s := f.State(); s.Settled() && writes > held || len(s.Unrecorded) == 0 && writes > held {
				t.Fatalf("settled after step %d of %v, with a write no record holds", i, order)
			}
		}
		begin := func(turn string) {
			f.Started(turn)
			f.NotKept(turn)
		}
		for i, st := range order {
			switch turn := st.who[0] == 't'; {
			case turn && st.what == start:
				begin(st.who)
			case turn && st.what == snap:
				writes++ // the turn's own work, in its snapshot as all before it is
				snapped = writes
			case turn:
				record(st.who, i)
			case st.what == start:
				f.CommandStarted(st.who)
			case st.what == write:
				writes++
			case st.what == end:
				f.CommandEnded(st.who)
			}
			check(i)
		}
		n := len(order)
		for i := n; i < n+delay; i++ {
			check(i)
		}
		begin("t_last")
		snapped = writes
		record("t_last", n+delay)
		check(n + delay)
		check(n + 2*delay)
		if s := f.State(); s.Settled() != really {
			t.Fatalf("after %v and one more turn: settled %v, want %v (unrecorded %v)", order, s.Settled(), really, s.Unrecorded)
		}
	}
	orders := 0
	// weave gives every order that keeps each line's own.
	var weave func(lines [][]step, order []step, really bool)
	weave = func(lines [][]step, order []step, really bool) {
		more := false
		for i, l := range lines {
			if len(l) == 0 {
				continue
			}
			more = true
			rest := slices.Clone(lines)
			rest[i] = l[1:]
			weave(rest, append(order[:len(order):len(order)], l[0]), really)
		}
		if !more {
			orders++
			for _, delay := range []int{0, 2} {
				run(order, delay, really)
			}
		}
	}
	turns := []step{{"t1", start}, {"t1", snap}, {"t1", end}, {"t2", start}, {"t2", snap}, {"t2", end}}
	command := func(who string) []step { return []step{{who, start}, {who, write}, {who, end}} }
	weave([][]step{turns, command("c1")}, nil, true)
	weave([][]step{turns, command("c1"), command("c2")}, nil, true)
	// A lost command: its write may come before or after control's word of it.
	for _, l := range [][]step{{{"c1", start}, {"c1", write}, {"c1", lost}}, {{"c1", start}, {"c1", lost}, {"c1", write}}} {
		weave([][]step{turns, l}, nil, false)
		weave([][]step{turns, l, command("c2")}, nil, false)
	}
	if want := 3 * (84 + 18480); orders != want {
		t.Fatalf("%d orders, want %d", orders, want)
	}
}
