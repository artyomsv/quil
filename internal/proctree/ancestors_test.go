package proctree

import (
	"os"
	"slices"
	"testing"
	"time"
)

func TestAncestors_Chain(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	table := []ProcessEntry{
		{PID: 1, PPID: 0, Name: "init", Start: at(1)},
		{PID: 10, PPID: 1, Name: "quild", Start: at(10)},
		{PID: 20, PPID: 10, Name: "bash", Start: at(20)},
		{PID: 30, PPID: 20, Name: "quil"},
		{PID: 40, PPID: 50, Name: "child of a reused id", Start: at(40)},
		{PID: 50, PPID: 1, Name: "newer", Start: at(50)},
		{PID: 60, PPID: 61}, {PID: 61, PPID: 60},
	}
	for pid, want := range map[int][]int{30: {20, 10, 1}, 40: nil, 60: {61}, 99: nil} {
		var got []int
		for _, e := range ancestors(table, pid) {
			got = append(got, e.PID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%d: %v, want %v", pid, got, want)
		}
	}
}

// The real table, on every system that CI has.
func TestAncestors_OfThisProcess(t *testing.T) {
	chain, err := Ancestors(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) == 0 || chain[0].PID != os.Getppid() || chain[0].Name == "" {
		t.Errorf("parents %+v, want %d first", chain, os.Getppid())
	}
}
