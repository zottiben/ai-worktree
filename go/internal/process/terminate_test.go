package process

import (
	"errors"
	"maps"
	"os"
	"slices"
	"testing"
)

func TestLineage(t *testing.T) {
	parents := map[int32]int32{10: 5, 5: 1, 1: 0, 7: 8, 8: 7}
	lookup := func(pid int32) (int32, error) {
		parent, ok := parents[pid]
		if !ok {
			return 0, errors.New("no such process")
		}
		return parent, nil
	}

	for _, tc := range []struct {
		name    string
		pid     int32
		want    []int32
		wantErr bool
	}{
		{"to-root", 10, []int32{1, 5, 10}, false},
		{"cycle", 7, []int32{7, 8}, false},
		{"broken-chain", 3, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lineage(tc.pid, lookup)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if pids := slices.Sorted(maps.Keys(got)); !slices.Equal(pids, tc.want) {
				t.Fatalf("lineage = %v, want %v", pids, tc.want)
			}
		})
	}
}

func TestFindOtherProcessesSkipsCaller(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	self := int32(os.Getpid())

	all, err := FindProcessesInWorktree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(all, func(p ProcessInfo) bool { return p.PID == self }) {
		t.Fatalf("test process %d not found in %s: %v", self, dir, all)
	}

	others, err := FindOtherProcessesInWorktree(dir)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(others, func(p ProcessInfo) bool { return p.PID == self }) {
		t.Fatalf("caller counted as another process: %v", others)
	}
}
