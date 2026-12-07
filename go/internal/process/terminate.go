package process

import (
	"os"
	"time"

	gopsutilprocess "github.com/shirou/gopsutil/v4/process"
)

// TerminateWorktreeProcesses finds every process whose cwd is within the given
// worktree path and terminates them.
//
// On unix it sends SIGTERM, waits up to gracePeriod for processes to exit,
// then SIGKILLs any survivors. On windows it uses TerminateProcess.
//
// The current process and its ancestor chain are never targeted, so the shell
// that invoked awt (and awt itself) survive.
//
// Returns the list of processes that were targeted. Errors only if the initial
// scan fails; individual kill failures (e.g. process already gone) are
// swallowed.
func TerminateWorktreeProcesses(worktreePath string, gracePeriod time.Duration) ([]ProcessInfo, error) {
	procs, err := FindProcessesInWorktree(worktreePath)
	if err != nil {
		return nil, err
	}
	own, err := lineage(int32(os.Getpid()), parentPID)
	if err != nil {
		// Without the full ancestor chain any target could be awt's own shell.
		return nil, nil
	}
	procs = withoutProcesses(procs, own)
	if len(procs) == 0 {
		return nil, nil
	}

	pids := make([]int32, len(procs))
	for i, p := range procs {
		pids[i] = p.PID
	}

	terminate(pids, gracePeriod)
	return procs, nil
}

// FindOtherProcessesInWorktree returns the processes inside a worktree other
// than the current process and its ancestors: awt and the shell or agent that
// ran it are not other users of the worktree. If the ancestor chain cannot be
// followed it returns every process, so a worktree is never wrongly thought
// idle.
func FindOtherProcessesInWorktree(worktreePath string) ([]ProcessInfo, error) {
	procs, err := FindProcessesInWorktree(worktreePath)
	if err != nil {
		return nil, err
	}
	own, err := Lineage()
	if err != nil {
		return procs, nil
	}
	return withoutProcesses(procs, own), nil
}

// Lineage returns the pids of the current process and its ancestors, such as
// the shell, agent or `awt get` subshell that ran this command.
func Lineage() (map[int32]struct{}, error) {
	return lineage(int32(os.Getpid()), parentPID)
}

func lineage(currentPID int32, lookupParent func(int32) (int32, error)) (map[int32]struct{}, error) {
	pids := map[int32]struct{}{
		currentPID: {},
	}

	for pid := currentPID; pid > 0; {
		parent, err := lookupParent(pid)
		if err != nil {
			return nil, err
		}
		if parent <= 0 {
			break
		}
		if _, seen := pids[parent]; seen {
			break
		}
		pids[parent] = struct{}{}
		pid = parent
	}
	return pids, nil
}

func withoutProcesses(procs []ProcessInfo, pids map[int32]struct{}) []ProcessInfo {
	filtered := procs[:0]
	for _, proc := range procs {
		if _, skip := pids[proc.PID]; skip {
			continue
		}
		filtered = append(filtered, proc)
	}
	return filtered
}

func parentPID(pid int32) (int32, error) {
	proc, err := gopsutilprocess.NewProcess(pid)
	if err != nil {
		return 0, err
	}
	return proc.Ppid()
}
