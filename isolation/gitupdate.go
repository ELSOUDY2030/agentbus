package isolation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/workspace"
)

// Update from the person's folder, as a three-way merge in the copy's private
// git repo (gitshadow.go). A sandbox session's copy falls behind the folder
// when another session applied, or the person edited: Apply then refuses the
// changed files as conflicts. An update brings the folder's current state into
// the copy so the session's own work sits on top of it, and the next Apply
// writes only that work.
//
// The three sides, all commits in the private repo:
//
//	base    the checkpoint the folder last matched: the last applied one, or
//	        Base. The merge base.
//	ours    the copy's head: the session's work.
//	theirs  a fresh snapshot of the person's folder as it is now, taken the
//	        same way a checkpoint is (tracked files, .gitignore and the built-in
//	        ignores respected), committed with base as its parent.
//
// A clean merge records theirs and the merge as two checkpoints and leaves the
// copy holding the merge; the folder is only read. A real conflict (the same
// lines changed on both sides) changes nothing and names the files, so the
// person can ask the agent to resolve it in a turn. A merge (merge true) goes
// on instead: each conflicting file enters the merge as git left it in the
// trial work directory (both sides between conflict markers), the merge is
// recorded like a clean one, and the files are named as Unresolved, so the
// agent's next turn resolves them and Apply writes only the session's work.
// git 2.37 has no
// `merge-tree --write-tree`, so the merge runs with `merge-recursive` against a
// throwaway index and work directory: the real copy is touched only once the
// merge is known to be clean.

// updateTmpDir holds an update's throwaway index files and merge work
// directory, beside the copy's other state. It is cleared before and after an
// update, so a stopped update leaves nothing behind.
func (s *Space) updateTmpDir() string { return filepath.Join(s.state(), "update-tmp") }

// mergeBase is the base a merge starts from: control's base, unless control has
// not heard of the copy's newest merge, which then stands for the folder as it
// read it (its theirs). Merging from control's older base would take a change
// the folder has undone since as the session's own work. Each merge keeps the
// base control gave it (theirsBaseLine), and control's base moves with
// everything it records of the folder: an apply, and the merge itself. While a
// merge may be in the copy and not in the record, control applies nothing
// (queue, mergeWaits). So a base still equal to the one the newest merge was
// given means control has not heard of it, and one that differs is newer. list
// is the copy's checkpoints.
func (s *Space) mergeBase(ctx context.Context, base string, list []Checkpoint) (string, error) {
	have := map[string]bool{}
	for _, c := range list {
		have[c.Name] = true
	}
	merged := ""
	for _, c := range list {
		if strings.HasPrefix(c.Name, "update.") && have[c.Name+".theirs"] {
			merged = c.Name // the list is oldest first: the last one is the newest
		}
	}
	if merged == "" {
		return base, nil
	}
	out, err := s.shadowGit(ctx, "log", "-1", "--format=%B", shadowRef(merged+".theirs"))
	if err != nil {
		return "", err
	}
	given, ok := theirsBase(string(out))
	if !ok {
		return base, nil // made by a build before merges kept their base
	}
	if given != base {
		return base, nil // control moved since
	}
	return merged + ".theirs", nil
}

// theirsBaseLine starts the line of a theirs checkpoint's message that keeps
// the base control gave its merge ("" for the copy's base).
const theirsBaseLine = "base: "

// theirsMessage is the message of a theirs checkpoint whose merge control
// gave base.
func theirsMessage(base string) string {
	return "checkpoint theirs\n\n" + theirsBaseLine + base
}

// theirsBase is the base a theirs checkpoint's message kept; ok is false on
// one made before merges kept it.
func theirsBase(message string) (base string, ok bool) {
	for _, l := range strings.Split(message, "\n") {
		if b, found := strings.CutPrefix(l, theirsBaseLine); found {
			return strings.TrimSpace(b), true
		}
		if l == strings.TrimSpace(theirsBaseLine) {
			return "", true
		}
	}
	return "", false
}

// mergeFolder is every update, under a fresh id. folders resolves the copy's
// folder references to the person's folders on this machine (the runner does,
// never this package). base is the merge-base checkpoint ("" means Base).
//
// It saves the copy as it stands first (UpdateResult.Ours), and the merge starts
// from that. So what no checkpoint holds yet, a command's or a lost turn's, is
// not lost. A copy that cannot be saved is not updated, and nothing in it
// changes. The merge and its record are then made in one ref transaction, and
// its files written from the record (inturn.go, writeUpdate). Whatever stops the
// write, the next update or turn finishes it: an update only goes forward.
//
// agent says a turn's agent may write in the copy meanwhile. With none, a disk
// that cannot swap two files is written by a plain rename (updateWriter.alone),
// and folders a turn left read-only are made writable, as a discard makes them.
func (s *Space) mergeFolder(ctx context.Context, base string, folders FolderPaths, merge, agent bool) (res UpdateResult, err error) {
	id, err := newUpdateID()
	if err != nil {
		return UpdateResult{}, err
	}
	unlock := lock(s)
	defer unlock()
	if agent {
		// Before anything is saved or merged: where files cannot be swapped into
		// the copy in one step there is no update, never an unsafe one.
		if err := canSwap(s, id); err != nil {
			return UpdateResult{}, err
		}
	}
	// An update left part way is finished first, so this one starts from the
	// copy holding that one whole. Its record goes with whatever this call
	// answers, an error too, so the agent is told what that merge did by the
	// call that finished it.
	fin, err := s.finishUpdatesLocked(ctx, !agent)
	defer func() { res.Finished = fin }()
	if err != nil {
		return UpdateResult{}, err
	}
	// Under this update's own name: an earlier attempt's save is never taken
	// for it.
	ours, err := s.gitCheckpointLocked(ctx, "update."+id+".ours")
	if err != nil {
		return UpdateResult{}, err
	}
	list, err := s.shadowCheckpoints(ctx)
	if err != nil {
		return UpdateResult{}, err
	}
	given := base
	base, err = s.mergeBase(ctx, base, list)
	if err != nil {
		return UpdateResult{}, err
	}
	baseName := base
	if baseName == "" {
		baseName = Base
	}
	if _, ok := findCheckpoint(list, baseName); !ok {
		// The baseline must be an active checkpoint reachable from HEAD; a
		// discarded one must not be a merge base.
		return UpdateResult{}, ErrNoCheckpoint
	}
	if len(list) == 0 {
		return UpdateResult{}, ErrNoCheckpoint
	}
	headName := list[len(list)-1].Name

	baseCommit, err := s.revCommit(ctx, shadowRef(baseName))
	if err != nil {
		return UpdateResult{}, err
	}
	oursCommit, err := s.revCommit(ctx, "HEAD")
	if err != nil {
		return UpdateResult{}, err
	}

	tmp := s.updateTmpDir()
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return UpdateResult{}, err
	}
	defer os.RemoveAll(tmp)

	// The repo above the folder, read once: theirs is staged by this read
	// (theirsWork) and the copy's checkpoints after the update keep it
	// (keepEnclosing), so both leave out the same files. Two reads let a
	// file the repo stopped tracking between them into theirs but out of
	// the kept list, and the copy then removing and making it again
	// applied its removal (Codex's review, 2026-12-13).
	if err := s.readEnclosing(folders, tmp); err != nil {
		return UpdateResult{}, err
	}
	if testAfterEnclosingRead != nil {
		testAfterEnclosingRead()
	}
	// theirs: a snapshot of the folder (or folders) as it is now, parented on
	// base.
	theirsCommit, theirsModes, err := s.commitTheirs(ctx, folders, baseCommit, baseName, theirsMessage(given), tmp)
	if err != nil {
		return UpdateResult{}, err
	}

	// A trial merge into a throwaway index and work directory, so the copy is
	// untouched until the merge is known to be clean.
	trialIdx := filepath.Join(tmp, "merge.idx")
	trialWT := filepath.Join(tmp, "merge-wt")
	if err := os.MkdirAll(trialWT, 0o700); err != nil {
		return UpdateResult{}, err
	}
	if _, err := s.shadowGitIn(ctx, trialWT, trialIdx, "read-tree", oursCommit); err != nil {
		return UpdateResult{}, err
	}
	_, _, code, rerr := s.runGitIn(ctx, trialWT, trialIdx, "merge-recursive", baseCommit, "--", oursCommit, theirsCommit)
	var unresolved []string
	switch {
	case code == 0:
		// clean
	case code == 1:
		// A real conflict: the same paths changed on both sides.
		conflicts, cerr := s.unmergedPaths(ctx, trialWT, trialIdx)
		if cerr != nil {
			return UpdateResult{}, cerr
		}
		if !merge {
			// Name them and change nothing.
			return UpdateResult{Clean: false, Conflicts: conflicts}, nil
		}
		// A merge: stage each conflicting file with both sides between conflict
		// markers, so the merge below writes it into the copy for the agent to
		// resolve. A conflict markers cannot show (a binary file, a link, a file
		// one side removed) would let one side win silently, so then the merge
		// changes nothing, as an update does, and names those files.
		unmergeable, err := s.stageResolved(ctx, trialIdx, tmp, conflicts)
		if err != nil {
			return UpdateResult{}, err
		}
		if len(unmergeable) > 0 {
			return UpdateResult{Clean: false, Conflicts: conflicts, Unmergeable: unmergeable}, nil
		}
		unresolved = conflicts
	default:
		if ctx.Err() != nil {
			return UpdateResult{}, ctx.Err()
		}
		_ = rerr
		return UpdateResult{}, errGit
	}

	mergedTree, err := s.shadowGitIn(ctx, trialWT, trialIdx, "write-tree")
	if err != nil {
		return UpdateResult{}, err
	}
	mergedTreeID := strings.TrimSpace(string(mergedTree))

	// Two checkpoints: theirs (the new baseline the folder matches) and the
	// merge (the copy's new head), named by the update's id.
	theirsName := "update." + id + ".theirs"
	mergedName := "update." + id

	// The merge commit has both sides as parents, so theirs stays reachable
	// from HEAD and its changeset can be read for the apply baseline.
	mergedCommit, err := s.commitTree(ctx, mergedTreeID, "checkpoint "+mergedName, oursCommit, theirsCommit)
	if err != nil {
		return UpdateResult{}, err
	}

	// Merged modes, a three-way merge of the restrictive permission bits git
	// cannot store (0600 and the like): for each file, the side that changed the
	// mode relative to the merge base wins, so the session's own mode changes are
	// kept and a mode the folder changed (and the session did not) is taken from
	// the folder. Overlaying every one of ours would revert a folder-only mode
	// change (a 0600 base the person relaxed to 0644). reconcileModes later
	// touches only files present in the merged tree, so stale entries are
	// harmless. "" is git's default (0644/0755): absence from a record.
	//
	// Known limit (TODO, 0.6.x): modes are matched by path, not by git's rename
	// detection, so a mode the folder changed on a path the session renamed is
	// not carried to the new path -- the renamed file keeps git's default rather
	// than the folder's restrictive bit. The content still merges (rename
	// followed); only the restrictive bit on that one renamed file is lost, never
	// widening another file, so it loosens at worst and never corrupts content.
	baseModes := s.loadModesRaw(baseName)
	oursModes := s.loadModesRaw(headName)
	seenMode := map[string]bool{}
	mergedModes := map[string]string{}
	chooseMode := func(p string) {
		if seenMode[p] {
			return
		}
		seenMode[p] = true
		chosen := theirsModes[p]
		if oursModes[p] != baseModes[p] {
			chosen = oursModes[p] // ours changed the mode from the base: keep ours
		}
		if chosen != "" {
			mergedModes[p] = chosen
		}
	}
	for p := range baseModes {
		chooseMode(p)
	}
	for p := range oursModes {
		chooseMode(p)
	}
	for p := range theirsModes {
		chooseMode(p)
	}

	// Record theirs' modes, then the merged modes, before the refs move: a
	// failed record never leaves a checkpoint without its modes.
	if err := s.writeModes(theirsName, theirsModes); err != nil {
		return UpdateResult{}, err
	}
	if err := s.writeModes(mergedName, mergedModes); err != nil {
		return UpdateResult{}, err
	}

	// Move HEAD and both checkpoint refs in one transaction, so a crash never
	// leaves HEAD advanced with no checkpoint, or theirs without its ref.
	stdin := "update refs/heads/main " + mergedCommit + "\n" +
		"update " + shadowRef(mergedName) + " " + mergedCommit + "\n" +
		"update " + shadowRef(theirsName) + " " + theirsCommit + "\n"
	taken, takenAs, err := s.takenIn(ctx, tmp, oursCommit, mergedCommit)
	if err != nil {
		return UpdateResult{}, err
	}
	rec := Update{ID: id, Ours: headName, Theirs: theirsName, Merged: mergedName, Unresolved: sortedUnion(unresolved, taken), Left: taken, LeftAs: takenAs}
	// What the merge did, in the same transaction, before any file of the copy is
	// written: every file of the merge is in git's objects now, and the record
	// says which checkpoints and which conflicts.
	line, err := s.saveUpdate(ctx, rec)
	if err != nil {
		return UpdateResult{}, err
	}
	stdin += line
	if !agent {
		if err := makeTreeWritable(s.Dir); err != nil {
			return UpdateResult{}, err
		}
	}
	// The repo above the folder as theirs read it, kept for the merge and
	// for theirs before the refs move (enclosing.go). It belongs to their
	// commits: a copy that does not advance never reads it, and a prune
	// removes it.
	if err := s.keepEnclosing(ctx, tmp, mergedCommit, theirsCommit); err != nil {
		return UpdateResult{}, err
	}
	if err := s.shadowGitStdin(ctx, stdin, "update-ref", "--stdin"); err != nil {
		return UpdateResult{}, err
	}
	// The one write. If it stops here, the record says so, and the same write
	// finishes it later.
	if err := s.writeUpdate(ctx, &rec, !agent); err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{Clean: true, Theirs: theirsName, Merged: mergedName, Ours: ours.Name, Unresolved: rec.Unresolved, Left: rec.Left, Kept: rec.Kept}, nil
}

// maxTaken is how many files an update may leave because the folder no longer
// ignores them. Each is named to the agent, in the record and to every apply.
var maxTaken = 200

// ErrTooManyTaken refuses an update that would leave more: nothing is changed.
var ErrTooManyTaken = errors.New("isolation: too many files are no longer ignored")

// takenIn are the files of the copy that the merge's ignore rules no longer leave
// out and the copy's own did, sorted, each with what it holds (LeftFile): the next
// checkpoint takes them, and they are nobody's work to apply until somebody looks
// at them. It is one walk of the copy by the merge's rules, whose .gitignore files
// are read from git and whose repo above is what readEnclosing read into tmp,
// before any file of the copy is written; and one by the copy's own when that
// finds any, to leave out a file made since the copy was saved.
func (s *Space) takenIn(ctx context.Context, tmp, ours, merged string) ([]string, map[string]string, error) {
	o, err := s.treeEntries(ctx, ours)
	if err != nil {
		return nil, nil, err
	}
	m, err := s.treeEntries(ctx, merged)
	if err != nil {
		return nil, nil, err
	}
	walk := func(w *gitWork, err error) (map[string]bool, error) {
		if err != nil {
			return nil, err
		}
		defer w.close()
		listed, _, _, err := walkTree(ctx, w.rt, w, nil, s.leaveIn(""))
		return listed, err
	}
	w, err := s.copyWorkUnder(ctx, filepath.Join(tmp, "up"))
	if err == nil {
		w.merged = func(p string) ([]byte, bool, bool, error) {
			e, there := m[p]
			if o[p] == e {
				return nil, there, false, nil
			}
			if !regularMode(e.mode) {
				return nil, there, true, nil // gone, or a link, which git reads no rules from
			}
			b, err := s.shadowGit(ctx, "cat-file", "blob", e.sha)
			return b, there, true, err
		}
	}
	listed, err := walk(w, err)
	if err != nil {
		return nil, nil, err
	}
	var taken []string
	for p := range listed {
		if _, ok := o[p]; ok {
			continue
		}
		if _, ok := m[p]; !ok {
			taken = append(taken, p)
		}
	}
	if len(taken) == 0 {
		return nil, nil, nil
	}
	if listed, err = walk(s.copyWork(ctx)); err != nil {
		return nil, nil, err
	}
	taken = slices.DeleteFunc(taken, func(p string) bool { return listed[p] })
	sort.Strings(taken)
	if len(taken) > maxTaken {
		return nil, nil, &tooManyTaken{len(taken), taken[0]}
	}
	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	as := map[string]string{}
	for _, p := range taken {
		as[p] = heldHash(root, p)
	}
	return taken, as, nil
}

// tooManyTaken is ErrTooManyTaken, naming one of the n files.
type tooManyTaken struct {
	n     int
	first string
}

func (e *tooManyTaken) Is(err error) bool { return err == ErrTooManyTaken }
func (e *tooManyTaken) Error() string {
	return "your folder no longer ignores " + strconv.Itoa(e.n) + " files that the copy holds, such as " + e.first +
		", so nothing was updated: they would be taken for the session's work. Ignore them in your folder again, or have the agent remove them from the copy, then update again"
}

// stageResolved records each conflicting path in the trial index idx at stage
// 0, so the index writes a tree. The trial work tree holds no file to take
// (merge-recursive writes there only what it can), so each file is built from
// the index's own stages: git merge-file joins both sides with conflict
// markers labelled for the agent. A path markers cannot show -- one side
// removed it, either side is a link or a nested repository, or merge-file
// cannot join it (binary) --
// is answered in unmergeable, sorted, and the index is then not to be used.
// Any path still unmerged after is an error, never a half-merged tree.
func (s *Space) stageResolved(ctx context.Context, idx, tmp string, paths []string) (unmergeable []string, err error) {
	out, _, _, err := s.runGitIn(ctx, tmp, idx, "ls-files", "-u", "-z")
	if err != nil {
		return nil, gitErr(ctx)
	}
	type entry struct{ mode, sha string }
	stages := map[string]map[string]entry{}
	for _, e := range strings.Split(string(out), "\x00") {
		// "<mode> <sha> <stage>\t<path>"
		tab := strings.IndexByte(e, '\t')
		if tab < 0 {
			continue
		}
		f := strings.Fields(e[:tab])
		if len(f) != 3 {
			continue
		}
		p := e[tab+1:]
		if stages[p] == nil {
			stages[p] = map[string]entry{}
		}
		stages[p][f[2]] = entry{f[0], f[1]}
	}
	blob := func(sha, name string) (string, error) {
		path := filepath.Join(tmp, name)
		b := []byte{}
		if sha != "" {
			var err error
			if b, err = s.shadowGit(ctx, "cat-file", "blob", sha); err != nil {
				return "", err
			}
		}
		return path, os.WriteFile(path, b, 0o600)
	}
	for _, p := range paths {
		st := stages[p]
		base, ours, theirs := st["1"], st["2"], st["3"]
		if !regularMode(ours.mode) || !regularMode(theirs.mode) {
			unmergeable = append(unmergeable, p)
			continue
		}
		o, err := blob(ours.sha, "merge-ours")
		if err != nil {
			return nil, err
		}
		b, err := blob(base.sha, "merge-base")
		if err != nil {
			return nil, err
		}
		t, err := blob(theirs.sha, "merge-theirs")
		if err != nil {
			return nil, err
		}
		// merge-file writes the joined file over its first argument and exits
		// with the number of conflicts; a negative exit is binary or an error.
		_, _, code, _ := s.runGitIn(ctx, tmp, idx, "merge-file", "-L", workspace.MergeOurs, "-L", "base", "-L", workspace.MergeTheirs, o, b, t)
		if code < 0 || code >= 128 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			unmergeable = append(unmergeable, p)
			continue
		}
		sha, err := s.shadowGitIn(ctx, tmp, idx, "hash-object", "-w", "--", o)
		if err != nil {
			return nil, err
		}
		// The mode is a three-way choice as well: the side that changed it from
		// the base wins, so the person's chmod +x survives a text conflict.
		mode := theirs.mode
		if base.mode == "" || ours.mode != base.mode {
			mode = ours.mode
		}
		// A stage-0 entry replaces every unmerged stage of the path.
		if _, err := s.shadowGitIn(ctx, tmp, idx, "update-index", "--add", "--cacheinfo", mode+","+strings.TrimSpace(string(sha))+","+p); err != nil {
			return nil, err
		}
	}
	if len(unmergeable) > 0 {
		sort.Strings(unmergeable)
		return unmergeable, nil
	}
	left, err := s.unmergedPaths(ctx, tmp, idx)
	if err != nil {
		return nil, err
	}
	if len(left) > 0 {
		return nil, errGit
	}
	return nil, nil
}

// regularMode: a git index mode of a regular file (plain or executable), the
// only kind conflict markers can show. Absent (one side removed it), a link
// (120000) or a nested repository (160000) is not.
func regularMode(m string) bool { return m == "100644" || m == "100755" }

// gitErr is errGit, or the context's error when it was stopped.
func gitErr(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errGit
}

// commitFolder snapshots the folder as a commit parented on parent, and answers
// the commit id and the folder's restrictive-mode map. It stages the folder
// through a throwaway index with the folder as the work tree, so nothing in the
// folder is written and the folder's own .git is never seen (GIT_DIR is the
// private repo). The built-in ignores (info/exclude) and the folder's own
// .gitignore are respected, the same as a checkpoint.
func (s *Space) commitFolder(ctx context.Context, folder, parent, message, tmp string) (commit string, modes map[string]string, err error) {
	idx := filepath.Join(tmp, "theirs.idx")
	// Seed the index from the merge base's tree first, so a file the base tracked
	// that now matches a .gitignore rule but is still present in the folder stays
	// tracked (git never ignores a file already in the index): add -A updates it,
	// rather than an empty index dropping it as if the folder had removed it. A
	// genuinely new ignored file is still left out, as git normally would.
	if _, err := s.shadowGitIn(ctx, folder, idx, "read-tree", parent); err != nil {
		return "", nil, err
	}
	// The person's side by the copy's one rule (nested.go): git's answer
	// of the person's own repos, each found from the person's folder.
	w, err := s.theirsWork(ctx, folder, tmp, "")
	if err != nil {
		return "", nil, err
	}
	defer w.close()
	if err := s.stageTree(ctx, folder, idx, w, nil, s.leaveIn("")); err != nil {
		return "", nil, err
	}
	treeOut, err := s.shadowGitIn(ctx, folder, idx, "write-tree")
	if err != nil {
		return "", nil, err
	}
	tree := strings.TrimSpace(string(treeOut))
	modes, err = s.modesIn(ctx, folder, idx)
	if err != nil {
		return "", nil, err
	}
	commit, err = s.commitTree(ctx, tree, message, parent)
	if err != nil {
		return "", nil, err
	}
	return commit, modes, nil
}

// testAfterEnclosingRead, in tests, is called once an update has read the
// repo above the person's folder, before it snapshots the folder.
var testAfterEnclosingRead func()

// theirsWork is the rules of the person's folder at top for an update's
// theirs: the folder read live, and the repo above it as readEnclosing read
// it into tmp, the same read the update keeps for the copy.
func (s *Space) theirsWork(ctx context.Context, folder, tmp, top string) (*gitWork, error) {
	w, err := s.newWork(ctx, folder, []string{""}, nil)
	if err != nil {
		return nil, err
	}
	w.up = func(dir string) (*enclosing, error) {
		if dir != "" {
			return nil, nil
		}
		return savedEnclosing(stagedUpDir(tmp, top))
	}
	w.offDisk = func(dir string) (*offDisk, error) {
		if dir != "" {
			return nil, nil
		}
		return readOffDisk(stagedUpDir(tmp, top))
	}
	return w, nil
}

// commitTheirs is the "theirs" side of an update: the person's folder as it
// is now, or for a copy of several folders, each folder at its name with what
// the copy holds beside them kept as base has it (no folder of the person's
// holds it). A folder that is not where it was (moved, removed, or not a
// folder) refuses the update with ErrNoFolder: its files are not gone, only
// out of reach, and must not be merged in as removed.
func (s *Space) commitTheirs(ctx context.Context, folders FolderPaths, parent, baseName, message, tmp string) (string, map[string]string, error) {
	at := func(ref string) (string, error) {
		p, ok := folders(ref)
		if !ok {
			return "", ErrNoFolder
		}
		if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
			return "", ErrNoFolder
		}
		return p, nil
	}
	if len(s.Folders) == 0 {
		src, err := at(s.Ref)
		if err != nil {
			return "", nil, err
		}
		return s.commitFolder(ctx, src, parent, message, tmp)
	}
	idx := filepath.Join(tmp, "theirs.idx")
	if _, err := s.shadowGitIn(ctx, s.noWork(), idx, "read-tree", parent); err != nil {
		return "", nil, err
	}
	modes := map[string]string{}
	for p, m := range s.loadModesRaw(baseName) {
		if !underFolder(p, s.Folders) {
			modes[p] = m
		}
	}
	for i, f := range s.Folders {
		src, err := at(f.Ref)
		if err != nil {
			return "", nil, err
		}
		w, err := s.theirsWork(ctx, src, tmp, f.Name)
		if err != nil {
			return "", nil, err
		}
		// The folder's side, staged on its own by the copy's one rule, seeded
		// from base's tree of it as one folder's is (commitFolder), then put in
		// place of what base holds under its name.
		sub := filepath.Join(tmp, "theirs-"+strconv.Itoa(i)+".idx")
		if _, _, code, _ := s.runGitIn(ctx, src, sub, "read-tree", parent+":"+f.Name); code != 0 {
			os.Remove(sub)
		}
		err = s.stageTree(ctx, src, sub, w, nil, s.leaveIn(f.Name))
		w.close()
		if err != nil {
			return "", nil, err
		}
		out, _, _, err := s.runGitIn(ctx, src, sub, "ls-files", "-s", "-z")
		if err != nil {
			return "", nil, gitErr(ctx)
		}
		sm, err := s.modesIn(ctx, src, sub)
		if err != nil {
			return "", nil, err
		}
		for p, m := range sm {
			modes[f.Name+"/"+p] = m
		}
		if _, err := s.shadowGitIn(ctx, s.noWork(), idx, "rm", "-r", "-q", "-f", "--cached", "--ignore-unmatch", "--", f.Name+"/"); err != nil {
			return "", nil, err
		}
		var in strings.Builder
		for _, e := range strings.Split(string(out), "\x00") {
			if tab := strings.IndexByte(e, '\t'); tab > 0 {
				in.WriteString(e[:tab] + "\t" + f.Name + "/" + e[tab+1:] + "\x00")
			}
		}
		if err := s.gitStdinIn(ctx, s.noWork(), idx, in.String(), "update-index", "-z", "--index-info"); err != nil {
			return "", nil, err
		}
	}
	treeOut, err := s.shadowGitIn(ctx, s.noWork(), idx, "write-tree")
	if err != nil {
		return "", nil, err
	}
	commit, err := s.commitTree(ctx, strings.TrimSpace(string(treeOut)), message, parent)
	if err != nil {
		return "", nil, err
	}
	return commit, modes, nil
}

// underFolder says whether a copy path is inside one of a copy's folders.
func underFolder(p string, folders []SpaceFolder) bool {
	for _, f := range folders {
		if strings.HasPrefix(p, f.Name+"/") {
			return true
		}
	}
	return false
}

// commitTree makes a commit object for tree with the given message and parents,
// moving no ref, and answers its id.
func (s *Space) commitTree(ctx context.Context, tree, message string, parents ...string) (string, error) {
	args := []string{"commit-tree", tree, "-m", message}
	for _, p := range parents {
		if p != "" {
			args = append(args, "-p", p)
		}
	}
	out, err := s.shadowGit(ctx, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// revCommit resolves ref to a commit id.
func (s *Space) revCommit(ctx context.Context, ref string) (string, error) {
	out, err := s.shadowGit(ctx, "rev-parse", "--verify", "-q", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", ErrNoCheckpoint
	}
	return id, nil
}

// unmergedPaths are the folder-relative paths the trial merge left unmerged in
// index idx (any stage above 0), sorted and unique: the files that conflicted.
func (s *Space) unmergedPaths(ctx context.Context, workTree, idx string) ([]string, error) {
	out, _, _, err := s.runGitIn(ctx, workTree, idx, "ls-files", "-u", "-z")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errGit
	}
	seen := map[string]bool{}
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry == "" {
			continue
		}
		// "<mode> <sha> <stage>\t<path>"
		tab := strings.IndexByte(entry, '\t')
		if tab < 0 {
			continue
		}
		seen[entry[tab+1:]] = true
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, nil
}

// modesIn is the restrictive-mode map of the files tracked in index idx, read
// from work tree wt: every regular file whose permission bits are not git's
// 0644 or 0755. It mirrors currentModes for a named index and work tree, so a
// theirs snapshot carries the folder's exact perms.
func (s *Space) modesIn(ctx context.Context, wt, idx string) (map[string]string, error) {
	out, _, _, err := s.runGitIn(ctx, wt, idx, "ls-files", "-z")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errGit
	}
	modes := map[string]string{}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(wt, filepath.FromSlash(p)))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if perm := fi.Mode().Perm(); perm != 0o644 && perm != 0o755 {
			modes[p] = "0" + strconv.FormatUint(uint64(perm), 8)
		}
	}
	return modes, nil
}

// runGitIn runs git against the private repo with a named work tree and index,
// so a call can stage or merge without disturbing the copy's own index or work
// tree. Like runGit, the caller decides which exit codes it accepts.
func (s *Space) runGitIn(ctx context.Context, workTree, indexFile string, args ...string) (stdout, stderr []byte, code int, err error) {
	return s.runGitFull(ctx, workTree, indexFile, args...)
}

// shadowGitIn runs git with a named work tree and index and accepts only a
// clean exit, as shadowGit does for the default work tree.
func (s *Space) shadowGitIn(ctx context.Context, workTree, indexFile string, args ...string) ([]byte, error) {
	out, _, _, err := s.runGitFull(ctx, workTree, indexFile, args...)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, errGit
	}
	return out, nil
}
