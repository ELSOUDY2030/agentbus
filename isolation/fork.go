package isolation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// A copy made from another copy (Request.From): a workspace whose turns run
// on a second workspace's files as they were at one of its checkpoints, never
// in that workspace's live copy (plans/DESIGN_one_writer.md section 2). The
// source keeps its one writer; the new copy has its own.
//
// It is made on the runner that holds the source, from the source alone:
//
//   - the source's whole folder is cloned, as a copy is made from the
//     person's folder (clonefile on APFS, reflinks where the disk has them, a
//     plain copy otherwise), so ignored folders (node_modules, build caches)
//     come with it;
//   - the source's private git is cloned under the source's lock, so no
//     checkpoint moves its refs half way through;
//   - the new copy's Base is the checkpoint's commit, and its files are reset
//     to it the way a discard resets a copy: every file the private git
//     records is the checkpoint's, a file added since is removed, and ignored
//     files stay as the clone found them.
//
// A copy that keeps no private git (an overlay on Linux, a copy built from a
// snapshot) keeps no commit to reset to. A fork of such a copy holds the
// source's files as they are when the fork is made, ignored folders included;
// the checkpoint must still be one the source holds.

// Refusals of a copy made from another copy. Fixed wording: none names a path.
const (
	refusedForkSource     = "the workspace it is made from has no copy on this runner to make it from"
	refusedForkKind       = "the copy of the workspace it is made from cannot be read"
	refusedForkCheckpoint = "the workspace it is made from has no checkpoint of that name: name base, or a turn of it that changed files"
	refusedForkSelf       = "a workspace cannot be made from its own copy"
	refusedForkRetired    = "the workspace it is made from is a git worktree, which AgentBus no longer makes copies from; apply its changes and start a new workspace from the folder"
)

// openFork makes the copy r asks for from r.From at r.FromCheckpoint. A retry
// of the job that made it finds the copy already there.
func openFork(r Request) (*Space, error) {
	if err := checkOpen(r); err != nil {
		return nil, err
	}
	src := r.From
	switch {
	case src == nil || src.Root == "":
		return nil, &Refusal{refusedForkSource}
	case src.ID == r.ID && src.Workdir == r.Workdir:
		return nil, &Refusal{refusedForkSelf}
	case Retired(src):
		return nil, &Refusal{refusedForkRetired}
	case src.hasShadow() && src.Dir != src.Root:
		return nil, &Refusal{refusedForkKind}
	case !checkpointName.MatchString(r.FromCheckpoint) || !gitRefSafe(r.FromCheckpoint):
		return nil, &Refusal{refusedForkCheckpoint}
	}
	if s, err := Load(r.Workdir, filepath.Join(r.Workdir, r.ID)); err == nil {
		return s, nil // a retry of the job that made it
	} else if errors.Is(err, ErrOldGit) || errors.Is(err, ErrDiscardRecovery) {
		return nil, err // a copy of its own, never moved aside for a new one
	}
	ctx := ctxOf(r)
	s := &Space{ID: r.ID, Key: r.Key.String(), Backend: Copy, Ref: src.Ref, Root: filepath.Join(r.Workdir, r.ID), Workdir: r.Workdir,
		Folders: append([]SpaceFolder(nil), src.Folders...), Nested: src.Nested, NoGitBelow: true,
		From: src.ID, FromCheckpoint: r.FromCheckpoint, stop: ctx}
	s.Dir = s.Root
	// What a failed attempt or a failed close left, with no record, is this
	// job's own: it is moved aside, never used (remove.go).
	if err := retire(s); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(r.Workdir, 0o700); err != nil {
		return nil, err
	}
	if !src.hasShadow() {
		return forkAsItIs(r, src, s)
	}
	// The source's files first, outside its lock: a clone of a large folder
	// on a disk with no clonefile takes a while, and the source's own turn
	// must not wait for it. Whatever the source's turn writes meanwhile, the
	// reset below puts back every file the checkpoint records.
	method, opaque, err := cloneTree(ctx, src.Root, s.Root)
	if err == nil {
		err = forkSaw(src, opaque)
	}
	if err != nil {
		retire(s)
		return nil, err
	}
	s.Method, s.Opaque = method, append([]string(nil), src.Opaque...)
	commit, err := cloneHistory(r, src, s)
	if err != nil {
		retire(s)
		return nil, err
	}
	// No .git below the top, as a copy of the person's folder holds none: one
	// a turn of the source made, or one a copy made before 0.6.11 kept
	// (nestedgit.go). Its rules are kept, as a copy keeps the person's.
	if err := leaveOutNestedGit(ctx, "", s.Root, s.placeNames(), s.nestedGitDir); err != nil {
		retire(s)
		return nil, err
	}
	// The private git now holds only the new copy's Base: the checkpoint's
	// commit. Every other checkpoint ref is the source's and goes, so the new
	// copy's checkpoints start at its Base.
	if err := s.rebase(r, commit); err != nil {
		retire(s)
		return nil, err
	}
	// The clone carried the source's top .git as it is now, which a checkpoint
	// never holds: the remotes, hooks, config, stashes and reflogs its turns
	// left. Each top gets a repo of its own built from it, as every copy of a
	// folder does (standalone.go), so a fork holds no more of it than a copy
	// of the person's folder would (found in review 2026-12-09).
	for _, name := range s.topNames() {
		if err := ownGit(ctx, s.Root, name, s.gitScratch()); err != nil {
			retire(s)
			return nil, err
		}
	}
	s.Shadow = true
	if err := s.record(); err != nil {
		retire(s)
		return nil, err
	}
	return s, nil
}

// forkAsItIs makes s from the files src holds now, for a source with no
// private git, and records them as s's Base in a private git of s's own.
func forkAsItIs(r Request, src, s *Space) (*Space, error) {
	b, ok := Get(src.Backend)
	if !ok {
		return nil, &Refusal{refusedForkKind}
	}
	list, err := b.Checkpoints(src)
	if err != nil {
		return nil, err
	}
	if _, ok := findCheckpoint(list, r.FromCheckpoint); !ok {
		return nil, &Refusal{refusedForkCheckpoint}
	}
	method, opaque, err := cloneTree(ctxOf(r), src.Dir, s.Root)
	if err == nil {
		err = forkSaw(src, opaque)
	}
	if err != nil {
		retire(s)
		return nil, err
	}
	s.Method, s.Opaque = method, append([]string(nil), src.Opaque...)
	// Each top gets a repo of its own, built from what the files hold there, so
	// the fork holds nothing of the person's .git (standalone.go).
	for _, name := range s.topNames() {
		if err := ownGit(ctxOf(r), s.Root, name, s.gitScratch()); err != nil {
			retire(s)
			return nil, err
		}
	}
	// Nor any .git below the top (nestedgit.go). The rules src kept for the
	// repos below its top come with it, as a fork of a copy with private git
	// clones them (cloneHistory), so those repos' files are the work here too.
	if kept := filepath.Join(src.state(), "folder-git"); exists(kept) {
		if err := os.MkdirAll(s.state(), 0o700); err != nil {
			retire(s)
			return nil, err
		}
		if _, _, err := cloneTree(ctxOf(r), kept, filepath.Join(s.state(), "folder-git")); err != nil {
			retire(s)
			return nil, err
		}
	}
	if err := leaveOutNestedGit(ctxOf(r), "", s.Root, s.placeNames(), s.nestedGitDir); err != nil {
		retire(s)
		return nil, err
	}
	s.Nested = true
	if err := s.initShadow(ctxOf(r)); err != nil {
		retire(s)
		return nil, err
	}
	s.Shadow = true
	if err := s.record(); err != nil {
		retire(s)
		return nil, err
	}
	return s, nil
}

// cloneHistory clones src's private git, its saved folder git and the
// checkpoint's mode record into s's state, under src's lock, and answers the
// checkpoint's commit. A checkpoint src does not hold as an active one is a
// Refusal.
func cloneHistory(r Request, src, s *Space) (string, error) {
	ctx := ctxOf(r)
	unlock := lock(src)
	defer unlock()
	list, err := src.shadowCheckpoints(ctx)
	if err != nil {
		return "", err
	}
	if _, ok := findCheckpoint(list, r.FromCheckpoint); !ok {
		return "", &Refusal{refusedForkCheckpoint}
	}
	out, err := src.shadowGit(ctx, "rev-parse", "--verify", "-q", shadowRef(r.FromCheckpoint)+"^{commit}")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(out))
	if err := os.MkdirAll(s.state(), 0o700); err != nil {
		return "", err
	}
	if _, _, err := cloneTree(ctx, src.gitShadowDir(), s.gitShadowDir()); err != nil {
		return "", err
	}
	if from := filepath.Join(src.state(), "folder-git"); exists(from) {
		if _, _, err := cloneTree(ctx, from, filepath.Join(s.state(), "folder-git")); err != nil {
			return "", err
		}
	}
	if err := s.writeModes(Base, src.loadModesRaw(r.FromCheckpoint)); err != nil {
		return "", err
	}
	return commit, nil
}

// rebase makes commit s's Base and only checkpoint, and resets s's files to
// it, as a discard to Base would.
func (s *Space) rebase(r Request, commit string) error {
	ctx := ctxOf(r)
	unlock := lock(s)
	defer unlock()
	refs, err := s.shadowGit(ctx, "for-each-ref", "--format=%(refname)", "refs/checkpoints/")
	if err != nil {
		return err
	}
	var stdin strings.Builder
	for _, ref := range strings.Fields(string(refs)) {
		if ref != shadowRef(Base) {
			stdin.WriteString("delete " + ref + "\n")
		}
	}
	stdin.WriteString("update " + shadowRef(Base) + " " + commit + "\n")
	if err := s.shadowGitStdin(ctx, stdin.String(), "update-ref", "--stdin"); err != nil {
		return err
	}
	// The index came with the clone of the source's private git, and names
	// each file by the source's inode. The clone gave every file a new one,
	// so a reset now would take every file as changed and write it again: a
	// removal and a new file each, two file events per file of the copy, and
	// the clone's shared blocks lost (measured 2026-12-02: about 196,600
	// events for 101,000 files). A refresh first reads each file and records
	// the new inode where its content is still what the index holds, so the
	// reset writes only the files that differ from the checkpoint. -q goes on
	// past a file that differs; the reset puts that one back.
	if _, _, code, err := s.runGitFull(ctx, s.Dir, "", "update-index", "-q", "--refresh"); err != nil && code != 1 {
		return gitErr(ctx)
	}
	return s.resetTo(ctx, Base)
}

// forkSaw fails with errNotRead when the clone of src could not list a
// folder (unlisted) that src's Base saw. A fork's Base is a checkpoint of
// src, which may hold files there: taken as opaque, the folder would be left
// out of the fork's later checkpoints, and those files recorded as removed.
// A fork's Opaque is its source's alone, as the checkpoint holds nothing
// under one of those.
func forkSaw(src *Space, unlisted []string) error {
	for _, u := range unlisted {
		if !underAny(u, src.Opaque) {
			return errNotRead
		}
	}
	return nil
}

// underAny says whether p is one of folders or inside one.
func underAny(p string, folders []string) bool {
	for _, f := range folders {
		if p == f || strings.HasPrefix(p, f+"/") {
			return true
		}
	}
	return false
}
