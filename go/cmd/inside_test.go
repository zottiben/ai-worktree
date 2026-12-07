package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zottiben/ai-worktree/go/internal/pool"
)

// TestFinishFromInsideCLI drives the binary from a shell whose current
// directory is the worktree being finished, as a person or agent would.
func TestFinishFromInsideCLI(t *testing.T) {
	bin := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "awt"), "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build awt: %v\n%s", err, out)
	}

	for _, tc := range []struct {
		scenario string
		script   string
		want     string
		removed  bool
	}{
		{"destroy", "awt destroy --yes", "Leave with: cd", true},
		{"destroy-by-name", "awt destroy 5 --yes", "Destroyed worktree 5", true},
		{"return", "awt return --yes", "so awt will not hand it out until you leave", false},
		{"destroy-in-get-shell", "", "Worktree was destroyed.", true},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			repo, poolDir, target, sibling := newDestroyPool(t, "")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("AWT_DIR", "")
			state, err := pool.ReadState(poolDir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.scenario != "destroy-in-get-shell" {
				// Leased by an earlier session, dirty, and with a dev server
				// still running in it.
				state.Worktrees[0].Leased = true
				state.Worktrees[0].LeaseHolder = "earlier-session"
				if err := os.WriteFile(filepath.Join(target, "scratch.txt"), []byte("scratch"), 0o644); err != nil {
					t.Fatal(err)
				}
				server := exec.Command("sleep", "30")
				server.Dir = target
				if err := server.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = server.Process.Kill()
					_ = server.Wait()
				})
			}
			state.Worktrees[1].Leased = true
			if err := pool.WriteState(poolDir, state); err != nil {
				t.Fatal(err)
			}

			var command *exec.Cmd
			if tc.scenario == "destroy-in-get-shell" {
				// get hands out 5; its subshell reads the destroy from stdin.
				command = exec.Command("awt", "get")
				command.Dir = repo
				command.Env = append(os.Environ(), "SHELL=/bin/sh")
				command.Stdin = strings.NewReader("awt destroy --yes\n")
			} else {
				command = exec.Command("/bin/sh", "-c", tc.script)
				command.Dir = target
			}
			out, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %v\n%s", command.Args, err, out)
			}
			if !strings.Contains(string(out), tc.want) || strings.Contains(string(out), "Warning") {
				t.Fatalf("want output containing %q and no warning:\n%s", tc.want, out)
			}
			if _, err := os.Stat(target); os.IsNotExist(err) != tc.removed {
				t.Fatalf("removed = %v, want %v\n%s", os.IsNotExist(err), tc.removed, out)
			}
			if _, err := os.Stat(filepath.Join(sibling, ".git")); err != nil {
				t.Fatalf("sibling must survive: %v", err)
			}
			state, err = pool.ReadState(poolDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, wt := range state.Worktrees {
				if wt.Path == target && (tc.removed || wt.Leased) {
					t.Fatalf("target must be removed or released: %+v", wt)
				}
			}
		})
	}
}
