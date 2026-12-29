package isolation

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
)

// diffNames are the paths that changed between two checkpoints of a git-backed
// copy, sorted.
func diffNames(t *testing.T, b Backend, s *Space, from, to string) []string {
	t.Helper()
	c, err := b.Diff(s, from, to)
	if err != nil {
		t.Fatalf("diff %s..%s: %v", from, to, err)
	}
	var out []string
	for _, ch := range c.Files {
		out = append(out, ch.Path)
	}
	sort.Strings(out)
	return out
}

func changesetNames(t *testing.T, s *Space, name string) []string {
	t.Helper()
	m := changeset(t, s, name)
	out := make([]string, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// A clean update brings the folder's changes into the copy next to the
// session's own, records theirs and the merge as checkpoints, and -- the point
// of the feature -- leaves theirs..merged holding only the session's work, so a
// later apply writes just that against the folder as it is now.
func TestUpdateCleanMerge(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\nline3\n", "keep.txt": "k\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}

	// The session's work in the copy: change line1 of a.txt, add ours.txt.
	fixture(t, s.Dir, map[string]string{"a.txt": "OURS\nline2\nline3\n", "ours.txt": "mine\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}

	// The folder moved on (another session applied, or the person edited):
	// change line3 of a.txt, add theirs.txt, and an ignored dependency folder.
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\nTHEIRS\n", "theirs.txt": "yours\n", "node_modules/pkg.txt": "junk\n"})

	res, err := b.UpdateFrom(s, "", at(src), false)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if !res.Clean {
		t.Fatalf("update was not clean: conflicts %v", res.Conflicts)
	}
	if res.Theirs == "" || res.Merged == "" {
		t.Fatalf("update recorded no checkpoints: %+v", res)
	}

	// The copy now holds both sides' work and the ignored folder is NOT merged.
	if got := read(t, filepath.Join(s.Dir, "a.txt")); got != "OURS\nline2\nTHEIRS\n" {
		t.Fatalf("a.txt did not three-way merge: %q", got)
	}
	if read(t, filepath.Join(s.Dir, "ours.txt")) != "mine\n" {
		t.Fatal("the session's own new file was lost by the update")
	}
	if read(t, filepath.Join(s.Dir, "theirs.txt")) != "yours\n" {
		t.Fatal("the folder's new file did not reach the copy")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "node_modules", "pkg.txt")); !os.IsNotExist(err) {
		t.Fatal("an ignored dependency folder was merged into the copy")
	}

	// The baseline the folder matches (theirs) carries the folder's changes;
	// theirs..merged is exactly the session's own work.
	if got, want := changesetNames(t, s, res.Theirs), []string{"a.txt", "theirs.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("theirs changeset = %v, want %v", got, want)
	}
	if got, want := diffNames(t, b, s, res.Theirs, res.Merged), []string{"a.txt", "ours.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("theirs..merged = %v, want the session's work %v", got, want)
	}
}

// A real conflict (the same lines changed on both sides) changes nothing in the
// copy and names the files, so the person can ask the agent to resolve it.
func TestUpdateConflictChangesNothing(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\n", "keep.txt": "k\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}

	fixture(t, s.Dir, map[string]string{"a.txt": "OURS\nline2\n", "ours.txt": "mine\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	// The folder changed the same line a different way.
	fixture(t, src, map[string]string{"a.txt": "THEIRS\nline2\n"})

	res, err := b.UpdateFrom(s, "", at(src), false)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if res.Clean {
		t.Fatal("a conflicting update reported clean")
	}
	if !reflect.DeepEqual(res.Conflicts, []string{"a.txt"}) {
		t.Fatalf("conflicts = %v, want [a.txt]", res.Conflicts)
	}
	if res.Merged != "" || res.Theirs != "" {
		t.Fatalf("a conflict recorded checkpoints: %+v", res)
	}
	// The copy is exactly as it was: the session's work intact, no theirs file.
	if got := read(t, filepath.Join(s.Dir, "a.txt")); got != "OURS\nline2\n" {
		t.Fatalf("the copy changed on a conflict: a.txt = %q", got)
	}
	if read(t, filepath.Join(s.Dir, "ours.txt")) != "mine\n" {
		t.Fatal("the session's work was disturbed by a conflicting update")
	}
	// Only Base and t1 remain: no update checkpoints were recorded.
	for _, n := range names(t, b, s) {
		if n != Base && n != "t1" {
			t.Fatalf("a conflict left checkpoint %q", n)
		}
	}
}

// Regression (Codex P2.5): an update must not revert a permission bit the folder
// changed and the session did not. Base keep.txt is 0600; the person relaxes the
// folder's copy to 0644; a clean update keeps 0644, not the session side's 0600.
func TestUpdateKeepsFolderOnlyModeChange(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "one\n", "keep.txt": "k\n"})
	if err := os.Chmod(filepath.Join(src, "keep.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	// The session edits a.txt (its own work), not keep.txt's mode.
	fixture(t, s.Dir, map[string]string{"a.txt": "one\nwork\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	// The person relaxes keep.txt in the folder to 0644.
	if err := os.Chmod(filepath.Join(src, "keep.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := b.UpdateFrom(s, "", at(src), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: clean=%v conflicts=%v err=%v", res.Clean, res.Conflicts, err)
	}
	fi, err := os.Lstat(filepath.Join(s.Dir, "keep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("keep.txt mode after update = %o, want 0644 (the folder's change kept, not reverted to 0600)", fi.Mode().Perm())
	}
}

// Regression (Codex r2 finding 3): a file the base tracked that the folder later
// adds to .gitignore -- while keeping the file -- must not vanish from the copy.
// theirs is seeded from the merge-base tree, so git keeps the still-present
// tracked file rather than treating a new ignore rule as a deletion.
func TestUpdateKeepsNewlyIgnoredTrackedFile(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "one\n", "keep.txt": "k\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	fixture(t, s.Dir, map[string]string{"a.txt": "one\nwork\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	// The person adds keep.txt to .gitignore in the folder but keeps the file.
	fixture(t, src, map[string]string{".gitignore": "keep.txt\n"})
	res, err := b.UpdateFrom(s, "", at(src), false)
	if err != nil || !res.Clean {
		t.Fatalf("update: clean=%v conflicts=%v err=%v", res.Clean, res.Conflicts, err)
	}
	if read(t, filepath.Join(s.Dir, "keep.txt")) != "k\n" {
		t.Fatalf("keep.txt was removed from the copy by a new ignore rule, want it kept")
	}
}

// A merge (UpdateFrom with merge) that meets a conflict does not stop: the
// conflicting file enters the copy with both sides between conflict markers,
// the clean parts merge as usual, the folder baseline moves to theirs, and the
// file is named Unresolved. The folder is only read.
func TestUpdateMergeLeavesMarkers(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\n", "b.txt": "b1\nb2\nb3\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	fixture(t, s.Dir, map[string]string{"a.txt": "OURS\nline2\n", "b.txt": "OURS\nb2\nb3\n", "ours.txt": "mine\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	fixture(t, src, map[string]string{"a.txt": "THEIRS\nline2\n", "b.txt": "b1\nb2\nTHEIRS\n", "theirs.txt": "yours\n"})
	before := read(t, filepath.Join(src, "a.txt"))

	res, err := b.UpdateFrom(s, "", at(src), true)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !res.Clean || res.Theirs == "" || res.Merged == "" {
		t.Fatalf("a merge did not record the merge: %+v", res)
	}
	if !reflect.DeepEqual(res.Unresolved, []string{"a.txt"}) || len(res.Conflicts) != 0 {
		t.Fatalf("unresolved = %v conflicts = %v, want unresolved [a.txt]", res.Unresolved, res.Conflicts)
	}
	got := read(t, filepath.Join(s.Dir, "a.txt"))
	for _, want := range []string{"<<<<<<< ", "OURS\n", "=======\n", "THEIRS\n", ">>>>>>> "} {
		if !strings.Contains(got, want) {
			t.Fatalf("a.txt holds no %q: %q", want, got)
		}
	}
	if got := read(t, filepath.Join(s.Dir, "b.txt")); got != "OURS\nb2\nTHEIRS\n" {
		t.Fatalf("b.txt did not merge cleanly beside the conflict: %q", got)
	}
	if read(t, filepath.Join(s.Dir, "theirs.txt")) != "yours\n" || read(t, filepath.Join(s.Dir, "ours.txt")) != "mine\n" {
		t.Fatal("a side's new file was lost by the merge")
	}
	// The baseline moved: theirs..merged is the session's work (with a.txt as
	// the agent must still resolve it), not the folder's changes.
	if got, want := diffNames(t, b, s, res.Theirs, res.Merged), []string{"a.txt", "b.txt", "ours.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("theirs..merged = %v, want %v", got, want)
	}
	if read(t, filepath.Join(src, "a.txt")) != before {
		t.Fatal("the merge wrote the person's folder")
	}
	if _, err := os.Stat(filepath.Join(src, ".git")); !os.IsNotExist(err) {
		t.Fatal("the merge made a .git in the person's folder")
	}
}

// A merge with no conflict behaves exactly as an update: nothing unresolved.
func TestUpdateMergeCleanIsUpdate(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\nline3\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	fixture(t, s.Dir, map[string]string{"a.txt": "OURS\nline2\nline3\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	fixture(t, src, map[string]string{"a.txt": "line1\nline2\nTHEIRS\n"})
	res, err := b.UpdateFrom(s, "", at(src), true)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !res.Clean || len(res.Unresolved) != 0 {
		t.Fatalf("a clean merge = %+v, want clean with nothing unresolved", res)
	}
	if got := read(t, filepath.Join(s.Dir, "a.txt")); got != "OURS\nline2\nTHEIRS\n" {
		t.Fatalf("a.txt = %q", got)
	}
}

// A conflict markers cannot show -- a binary file, or one side removed the
// file the other changed -- makes a merge change nothing and names it, so no
// side's change is lost silently (review finding, 2026-11-24).
func TestUpdateMergeRefusesUnmergeable(t *testing.T) {
	for name, folderSide := range map[string]func(t *testing.T, src string){
		"binary": func(t *testing.T, src string) {
			if err := os.WriteFile(filepath.Join(src, "a.bin"), []byte("THEIRS\x00\x01"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, src string) {
			if err := os.Remove(filepath.Join(src, "a.bin")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			src := t.TempDir()
			fixture(t, src, map[string]string{"a.bin": "base\x00\x01", "t.txt": "x\n"})
			b, s := open(t, Copy, src)
			if !s.hasShadow() {
				t.Skip("the copy made no shadow repo on this disk")
			}
			fixture(t, s.Dir, map[string]string{"a.bin": "OURS\x00\x01"})
			if _, err := b.Checkpoint(s, "t1"); err != nil {
				t.Fatal(err)
			}
			folderSide(t, src)
			res, err := b.UpdateFrom(s, "", at(src), true)
			if err != nil {
				t.Fatalf("merge: %v", err)
			}
			if res.Clean || !reflect.DeepEqual(res.Unmergeable, []string{"a.bin"}) || res.Merged != "" {
				t.Fatalf("merge = %+v, want nothing changed with a.bin unmergeable", res)
			}
			if got := read(t, filepath.Join(s.Dir, "a.bin")); got != "OURS\x00\x01" {
				t.Fatalf("the copy changed: %q", got)
			}
		})
	}
}

// A text conflict in a file whose mode the person changed keeps the person's
// mode in the merge: the side that changed it from the base wins (review
// finding, 2026-11-24: the session's mode always won and Apply undid chmod +x).
func TestUpdateMergeKeepsFolderMode(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{"run.sh": "echo one\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	fixture(t, s.Dir, map[string]string{"run.sh": "echo OURS\n"})
	if _, err := b.Checkpoint(s, "t1"); err != nil {
		t.Fatal(err)
	}
	fixture(t, src, map[string]string{"run.sh": "echo THEIRS\n"})
	if err := os.Chmod(filepath.Join(src, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := b.UpdateFrom(s, "", at(src), true)
	if err != nil || !res.Clean || len(res.Unresolved) != 1 {
		t.Fatalf("merge: %+v %v", res, err)
	}
	fi, err := os.Stat(filepath.Join(s.Dir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("run.sh mode = %v, want the folder's executable bit kept", fi.Mode().Perm())
	}
	if diff := diffNames(t, b, s, res.Theirs, res.Merged); !reflect.DeepEqual(diff, []string{"run.sh"}) {
		t.Fatalf("theirs..merged = %v", diff)
	}
}

func TestRegularMode(t *testing.T) {
	for m, want := range map[string]bool{"100644": true, "100755": true, "": false, "120000": false, "160000": false} {
		if regularMode(m) != want {
			t.Errorf("regularMode(%q) = %v, want %v", m, !want, want)
		}
	}
}

// at finds every folder reference at path: a copy of one folder.
func at(path string) FolderPaths {
	return func(string) (string, bool) { return path, true }
}

// An update writes over the copy's files, so it saves the copy as it stands
// first: work no checkpoint holds stays, a command's after a turn and a lost
// turn's before any, and it is in what the next turn's end tells. A discard back
// to the save keeps it too. An update of a running turn is the same (inturn_test.go).
func TestUpdateKeepsWorkNoTurnRecorded(t *testing.T) {
	for name, turn := range map[string]bool{"a command's": true, "a lost first turn's": false} {
		for _, undo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, undone %v", name, undo), func(t *testing.T) {
				src := t.TempDir()
				fixture(t, src, map[string]string{"person.txt": "p0\n", "a.txt": "a\n"})
				b, s := open(t, Copy, src)
				if !s.hasShadow() {
					t.Skip("the copy made no shadow repo on this disk")
				}
				from := Base
				if turn {
					fixture(t, s.Dir, map[string]string{"a.txt": "turn\n"})
					c, err := b.Checkpoint(s, "t1")
					if err != nil {
						t.Fatal(err)
					}
					from = c.Name
				}
				work := map[string]string{"a.txt": "since\n", "new.txt": "new\n"}
				fixture(t, s.Dir, work)
				fixture(t, src, map[string]string{"person.txt": "p1\n"})
				res, err := b.UpdateFrom(s, "", at(src), false)
				if err != nil || !res.Clean {
					t.Fatalf("update: %+v %v", res, err)
				}
				wantFiles(t, s.Dir, map[string]string{"person.txt": "p1\n"})
				if undo {
					if err := b.RestoreTo(s, res.Ours); err != nil {
						t.Fatal(err)
					}
					wantFiles(t, s.Dir, map[string]string{"person.txt": "p0\n"})
				}
				wantFiles(t, s.Dir, work)
				end, err := b.Checkpoint(s, "t2")
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"a.txt", "new.txt", "person.txt"}
				if undo {
					want = want[:2]
				}
				if got := diffNames(t, b, s, from, end.Name); !reflect.DeepEqual(got, want) {
					t.Errorf("the next turn's end tells of %v, want %v", got, want)
				}
			})
		}
	}
}

// A copy that cannot be saved is not updated, and nothing in it changes.
func TestUpdateThatCannotSaveChangesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	src := t.TempDir()
	fixture(t, src, map[string]string{"person.txt": "p0\n"})
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	fixture(t, s.Dir, map[string]string{"new.txt": "new\n", "locked/f.txt": "f\n"})
	locked := filepath.Join(s.Dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	before, err := b.Checkpoints(s)
	if err != nil {
		t.Fatal(err)
	}
	fixture(t, src, map[string]string{"person.txt": "p1\n"})
	if res, err := b.UpdateFrom(s, "", at(src), false); err == nil {
		t.Fatalf("it updated a copy it could not save: %+v", res)
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, s.Dir, map[string]string{"person.txt": "p0\n", "new.txt": "new\n", "locked/f.txt": "f\n"})
	if after, err := b.Checkpoints(s); err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("checkpoints %v, want %v (%v)", after, before, err)
	}
}

// Every point an update can stop at, from the save to its last record, for a
// clean merge and one with a conflict. Then the update again, with the folder as
// it was or changed once more, or a discard to the save instead. The copy ends
// as if nothing had stopped, what each merge left for a look is in the copy's
// records, and theirs to merged, what an apply writes, is the session's work.
func TestUpdateStoppedAnywhere(t *testing.T) {
	type stopped struct{}
	stop := errors.New("stopped")
	t.Cleanup(func() { testStopWrite, testBeforeSwap, testAfterMove, testAfterEnclosingRead = nil, nil, nil, nil })
	work := map[string]string{"a.txt": "OURS\nline2\nline3\n", "mine.txt": "mine\n"}
	files := func(s *Space) string {
		var out []string
		filepath.WalkDir(s.Dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				fi, _ := d.Info()
				rel, _ := filepath.Rel(s.Dir, p)
				out = append(out, fmt.Sprintf("%s %s %q", rel, fi.Mode(), read(t, p)))
			}
			return nil
		})
		return strings.Join(out, "\n")
	}
	for _, conflict := range []bool{false, true} {
		folder := map[string]string{"a.txt": "line1\nline2\nFOLDER\n", "new.txt": "new\n"}
		var marked []string
		if conflict {
			folder["a.txt"], marked = "FOLDER\nline2\nline3\n", []string{"a.txt"}
		}
		// run does one update that stops at point at, then ends it by how. The
		// number of points is known once a run meets none. at 0 stops nowhere.
		run := func(stopAt int, how string) (after string, met bool) {
			src := t.TempDir()
			fixture(t, src, map[string]string{"a.txt": "line1\nline2\nline3\n", "gone.txt": "g\n", "mode.txt": "m\n"})
			b, s := open(t, Copy, src)
			if !s.hasShadow() {
				t.Skip("the copy made no shadow repo on this disk")
			}
			fixture(t, s.Dir, map[string]string{"a.txt": work["a.txt"]})
			if _, err := b.Checkpoint(s, "t1"); err != nil {
				t.Fatal(err)
			}
			fixture(t, s.Dir, work) // mine.txt is in no checkpoint
			before := files(s)
			fixture(t, src, folder)
			if err := errors.Join(os.Remove(filepath.Join(src, "gone.txt")), os.Chmod(filepath.Join(src, "mode.txt"), 0o600)); err != nil {
				t.Fatal(err)
			}
			n := 0
			point := func(string) error {
				if n++; n == stopAt {
					met = true
					return stop
				}
				return nil
			}
			testStopWrite, testBeforeSwap, testAfterMove = point, point, point
			testAfterEnclosingRead = func() { // saved, not merged yet
				if point("") != nil {
					panic(stopped{})
				}
			}
			var res UpdateResult
			func() {
				defer func() {
					if r := recover(); r != nil && r != any(stopped{}) {
						panic(r)
					}
				}()
				var err error
				if res, err = b.UpdateFrom(s, "", at(src), true); (err == nil) != !met || met && !errors.Is(err, stop) {
					t.Fatalf("stopped at %d: %+v %v", stopAt, res, err)
				}
			}()
			testStopWrite, testBeforeSwap, testAfterMove, testAfterEnclosingRead = nil, nil, nil, nil
			if stopAt > n+1 {
				return "", false
			}
			if stopAt == n+1 { // all is written, and the record does not say so yet
				u := func() Update {
					us, err := UpdatesBetween(s, "t1", "")
					if err != nil || len(us) != 1 {
						t.Fatalf("records: %+v %v", us, err)
					}
					return us[0]
				}()
				u.Written = false
				line, err := s.saveUpdate(t.Context(), u)
				if err == nil {
					err = s.shadowGitStdin(t.Context(), line, "update-ref", "--stdin")
				}
				if err != nil {
					t.Fatal(err)
				}
				met = true
			}
			name := fmt.Sprintf("conflict %v, stop %d, then %s", conflict, stopAt, how)
			if how == "discard" {
				list, err := b.Checkpoints(s)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(list, func(c Checkpoint) bool { return strings.HasSuffix(c.Name, ".ours") })
				if err := b.RestoreTo(s, list[i].Name); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				if us, err := FinishUpdates(s); err != nil || len(us) != 0 || files(s) != before {
					t.Errorf("%s: finished %+v (%v), the copy holds\n%s\nwant\n%s", name, us, err, files(s), before)
				}
				return "", met
			}
			if how == "changed" {
				fixture(t, src, map[string]string{"new.txt": "newer\n", "later.txt": "later\n"})
			}
			if res, err := b.UpdateFrom(s, "", at(src), true); err != nil || !res.Clean {
				t.Fatalf("%s: %+v %v", name, res, err)
			}
			us, err := UpdatesBetween(s, "t1", "")
			if err != nil || len(us) == 0 {
				t.Fatalf("%s: records %+v %v", name, us, err)
			}
			var look []string
			for _, u := range us {
				look = sortedUnion(look, u.Unresolved)
				if !u.Written || len(u.Left) != 0 || len(u.Kept) != 0 {
					t.Errorf("%s: %+v, want it written and nothing left", name, u)
				}
			}
			if !slices.Equal(look, marked) {
				t.Errorf("%s: for a look %v, want %v", name, look, marked)
			}
			last := us[len(us)-1]
			if got := diffNames(t, b, s, last.Theirs, last.Merged); !slices.Equal(got, []string{"a.txt", "mine.txt"}) {
				t.Errorf("%s: an apply would write %v, want the session's files alone", name, got)
			}
			return files(s), met
		}
		ends := []string{"changed"} // a clean merge's points are a part of the other's
		if conflict {
			ends = []string{"again", "changed", "discard"}
		}
		for _, how := range ends {
			want, _ := run(0, how)
			points := 0
			for stopAt := 1; ; stopAt++ {
				got, met := run(stopAt, how)
				if !met {
					break
				}
				points++
				if got != want {
					t.Errorf("conflict %v, stop %d, then %s: the copy holds\n%s\nwant\n%s", conflict, stopAt, how, got, want)
				}
			}
			if points < 10 {
				t.Errorf("it stopped at %d points, want every one", points)
			}
		}
	}
}

// What an update between turns met with the reset it used to be, met by the one
// write: a folder a turn made read-only is written, an ignored file in the way
// is kept and named, one the folder tracks though ignored stays tracked, and a
// disk with no swap is served.
func TestUpdateBetweenTurnsWrites(t *testing.T) {
	for _, swaps := range []bool{true, false} {
		t.Run(fmt.Sprintf("swap %v", swaps), func(t *testing.T) {
			if !swaps {
				swapRename = func(*os.File, string, *os.File, string) error { return syscall.ENOTSUP }
				t.Cleanup(func() { swapRename = renameSwap })
			}
			src := t.TempDir()
			fixture(t, src, map[string]string{".gitignore": "*.log\n", "ro/a.txt": "a\n", "ro/gone.txt": "g\n", "b.txt": "b\n", "was.log": "x\n"})
			gitDo(t, src, "init", "-q")
			gitDo(t, src, "add", "-f", ".")
			b, s := open(t, Copy, src)
			if !s.hasShadow() {
				t.Skip("the copy made no shadow repo on this disk")
			}
			fixture(t, s.Dir, map[string]string{"run.log": "the session's log\n", "mine.txt": "mine\n"})
			if err := os.Chmod(filepath.Join(s.Dir, "ro"), 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(filepath.Join(s.Dir, "ro"), 0o755) })
			fixture(t, src, map[string]string{"ro/a.txt": "a2\n", "b.txt": "b2\n", "run.log": "the folder's\n", "new.log": "tracked\n"})
			gitDo(t, src, "add", "-f", "run.log", "new.log")
			if err := os.Remove(filepath.Join(src, "ro", "gone.txt")); err != nil {
				t.Fatal(err)
			}
			res, err := b.UpdateFrom(s, "", at(src), true)
			if err != nil || !slices.Equal(res.Left, []string{"run.log"}) {
				t.Fatalf("update: %+v %v, want run.log left", res, err)
			}
			wantFiles(t, s.Dir, map[string]string{"ro/a.txt": "a2\n", "b.txt": "b2\n", "new.log": "tracked\n", "was.log": "x\n"})
			if _, err := os.Lstat(filepath.Join(s.Dir, "ro", "gone.txt")); !os.IsNotExist(err) {
				t.Errorf("a file the folder removed is still there: %v", err)
			}
			if got := read(t, filepath.Join(s.Dir, "run.log")); !strings.Contains(got, "the session's log") {
				t.Errorf("run.log holds %q: the session's was dropped", got)
			}
			end, err := b.Checkpoint(s, "t2")
			if err != nil {
				t.Fatal(err)
			}
			if got := diffNames(t, b, s, res.Theirs, end.Name); !slices.Equal(got, []string{"mine.txt", "run.log"}) {
				t.Errorf("the next turn's work over the folder: %v, want mine.txt, and run.log, which an apply refuses", got)
			}
		})
	}
}

// A file the copy leaves out, which the folder no longer ignores (Codex's review,
// 2026-12-28): the update leaves it and names it with what it holds, in a turn
// and between turns, at the top and in a folder it had left out whole, whether the
// copy's folder is a repo or sits inside one. A file the turn made, and one still
// ignored, are not named. A stopped write tells the same once it is finished.
func TestUpdateNamesWhatTheFolderNoLongerIgnores(t *testing.T) {
	for _, above := range []bool{false, true} {
		for _, inTurn := range []bool{false, true} {
			t.Run(fmt.Sprintf("above %v, in a turn %v", above, inTurn), func(t *testing.T) {
				repo := t.TempDir()
				src, rules := repo, ".gitignore"
				if above {
					src = filepath.Join(repo, "pkg")
				}
				fixture(t, src, map[string]string{"a.txt": "a\n"})
				fixture(t, repo, map[string]string{rules: "*.log\ngen/\nkeep.me\n"})
				gitDo(t, repo, "init", "-q")
				gitDo(t, repo, "add", ".")
				b, s := open(t, Copy, src)
				if !s.hasShadow() {
					t.Skip("the copy made no shadow repo on this disk")
				}
				fixture(t, s.Dir, map[string]string{"cache.log": "made\n", "gen/x/y.o": "y\n", "keep.me": "k\n", "mine.txt": "mine\n"})
				fixture(t, repo, map[string]string{rules: "keep.me\n"})
				gitDo(t, repo, "add", ".")
				stopWrite(t, func(p string) error { return errors.New("stopped") })
				// Made by the turn's own process once the copy is saved.
				testAfterEnclosingRead = func() { fixture(t, s.Dir, map[string]string{"late.txt": "late\n"}) }
				t.Cleanup(func() { testAfterEnclosingRead = nil })
				update := func() (UpdateResult, error) {
					if inTurn {
						return b.UpdateInTurn(s, "", at(src))
					}
					return b.UpdateFrom(s, "", at(src), true)
				}
				if _, err := update(); err == nil {
					t.Fatal("the stopped write answered no error")
				}
				testStopWrite = nil
				if _, err := update(); err != nil {
					t.Fatal(err)
				}
				us, err := UpdatesBetween(s, Base, "")
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"cache.log", "gen/x/y.o"}
				u := us[0]
				if len(us) != 2 || !slices.Equal(u.Left, want) || !slices.Equal(u.Unresolved, want) || u.LeftAs["cache.log"] != sha("made\n") || len(us[1].Left) != 0 {
					t.Fatalf("records %+v, want the first to leave %v", us, want)
				}
				wantFiles(t, s.Dir, map[string]string{"cache.log": "made\n", "gen/x/y.o": "y\n"})
			})
		}
	}
}

// More of them than can be named: the update is refused and nothing changes.
func TestUpdateRefusesTooManyNoLongerIgnored(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, map[string]string{".gitignore": "web/node_modules/\n", "a.txt": "a\n"})
	gitDo(t, src, "init", "-q")
	b, s := open(t, Copy, src)
	if !s.hasShadow() {
		t.Skip("the copy made no shadow repo on this disk")
	}
	many := map[string]string{}
	for i := range maxTaken + 1 {
		many[fmt.Sprintf("web/node_modules/m%03d/i.js", i)] = "x\n"
	}
	fixture(t, s.Dir, many)
	fixture(t, src, map[string]string{".gitignore": "\n", "a.txt": "a2\n"})
	_, err := b.UpdateFrom(s, "", at(src), true)
	if !errors.Is(err, ErrTooManyTaken) || !strings.Contains(err.Error(), fmt.Sprintf("%d files", maxTaken+1)) || !strings.Contains(err.Error(), "web/node_modules/m000/i.js") {
		t.Fatalf("update: %v, want it refused, naming how many and one", err)
	}
	wantFiles(t, s.Dir, map[string]string{"a.txt": "a\n", ".gitignore": "web/node_modules/\n"})
	if us, err := UpdatesBetween(s, Base, ""); err != nil || len(us) != 0 {
		t.Fatalf("records %+v %v, want none", us, err)
	}
}

func sha(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}
