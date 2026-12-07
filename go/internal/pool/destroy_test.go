package pool

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestClassifyDisposable(t *testing.T) {
	repo := newTestRepo(t)
	poolDir := newPoolDir(t)

	wt, err := Acquire(repo, poolDir, 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Return it: idle, clean, detached at the merged default tip.
	if err := Release(poolDir, wt); err != nil {
		t.Fatal(err)
	}

	state, _ := ReadState(poolDir)
	target := classifyForDestroy(state.Worktrees[0])
	if !target.hasClass(DestroyDisposable) {
		t.Errorf("want disposable, got classes %v", target.Classes)
	}
}

func TestClassifyLeased(t *testing.T) {
	repo := newTestRepo(t)
	poolDir := newPoolDir(t)

	if _, err := AcquireLease(repo, poolDir, 4, nil, "h"); err != nil {
		t.Fatal(err)
	}
	state, _ := ReadState(poolDir)
	target := classifyForDestroy(state.Worktrees[0])
	if !target.hasClass(DestroyLeased) {
		t.Errorf("want leased, got classes %v", target.Classes)
	}
}

func TestClassifyDirty(t *testing.T) {
	repo := newTestRepo(t)
	poolDir := newPoolDir(t)

	wt, err := Acquire(repo, poolDir, 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Release(poolDir, wt); err != nil {
		t.Fatal(err)
	}
	// Introduce an untracked change.
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	state, _ := ReadState(poolDir)
	target := classifyForDestroy(state.Worktrees[0])
	if !target.hasClass(DestroyDirty) {
		t.Errorf("want dirty, got classes %v", target.Classes)
	}
}

func TestClassifyCommits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		branch string
		want   DestroyClass
	}{
		{"on-branch", "feature", DestroyDisposable},
		{"detached", "", DestroyUnbranched},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestRepo(t)
			poolDir := newPoolDir(t)
			wt, err := Acquire(repo, poolDir, 4, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := Release(poolDir, wt); err != nil {
				t.Fatal(err)
			}
			if tc.branch != "" {
				gitRun(t, wt, "checkout", "-qb", tc.branch)
			}
			gitRun(t, wt, "commit", "--allow-empty", "-qm", "work not on main")

			state, _ := ReadState(poolDir)
			target := classifyForDestroy(state.Worktrees[0])
			if !slices.Equal(target.Classes, []DestroyClass{tc.want}) {
				t.Fatalf("want only %s, got %v (%v)", tc.want, target.Classes, target.Risks)
			}
			if target.Branch != tc.branch {
				t.Fatalf("want branch %q, got %q", tc.branch, target.Branch)
			}
		})
	}
}

// TestAllows checks what a destroy may remove without touching disk.
func TestAllows(t *testing.T) {
	disposable := DestroyTarget{Class: DestroyDisposable, Classes: []DestroyClass{DestroyDisposable}}
	risky := DestroyTarget{Class: DestroyLeased, Classes: []DestroyClass{DestroyLeased, DestroyDirty}}

	for _, tc := range []struct {
		name         string
		target       DestroyTarget
		named        bool
		accepted     []DestroyClass
		ok           bool
		confirmation bool
		nameRequired bool
	}{
		{"disposable-bulk", disposable, false, nil, true, false, false},
		{"disposable-named", disposable, true, nil, true, false, false},
		{"risky-named-unaccepted", risky, true, nil, false, true, false},
		{"risky-named-partly-accepted", risky, true, []DestroyClass{DestroyLeased}, false, true, false},
		{"risky-named-accepted", risky, true, []DestroyClass{DestroyLeased, DestroyDirty}, true, false, false},
		{"risky-bulk-accepted", risky, false, DestroyRisks(), false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, skip := DestroyOptions{Accepted: tc.accepted}.allows(tc.target, tc.named)
			if ok != tc.ok || skip.NeedsConfirmation != tc.confirmation || skip.NameRequired != tc.nameRequired {
				t.Fatalf("got ok=%v skip=%+v", ok, skip)
			}
		})
	}
}

// TestDestroyPoolNeverRemovesRisky proves a bulk --all destroy leaves a leased
// worktree in place even with every risk accepted, and says to name it.
func TestDestroyPoolNeverRemovesRisky(t *testing.T) {
	repo := newTestRepo(t)
	poolDir := newPoolDir(t)

	wt, err := AcquireLease(repo, poolDir, 4, nil, "h")
	if err != nil {
		t.Fatal(err)
	}

	result, err := DestroyPool(poolDir, DestroyOptions{Accepted: DestroyRisks()})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Destroyed) != 0 {
		t.Errorf("bulk destroy removed %d worktrees, want 0 (leased is never bulk-removable)", len(result.Destroyed))
	}
	if _, err := os.Stat(wt); err != nil {
		t.Errorf("leased worktree must survive bulk destroy: %v", err)
	}
	if len(result.Skipped) != 1 || !result.Skipped[0].NameRequired {
		t.Errorf("expected a name-required skip, got %+v", result.Skipped)
	}
}
