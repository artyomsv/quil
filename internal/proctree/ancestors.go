package proctree

// Ancestors returns the parents of the process pid, nearest first, as far as
// they still run.
func Ancestors(pid int) ([]ProcessEntry, error) {
	table, err := readTable()
	if err != nil {
		return nil, err
	}
	chain := ancestors(table, pid)
	if tableHasStarts {
		return chain, nil
	}
	pids := []int{pid}
	for _, e := range chain {
		pids = append(pids, e.PID)
	}
	return ancestors(enrichStarts(table, pids), pid), nil
}

// ancestors ends the chain where a parent id belongs to a newer process, as
// Build does, and at a cycle.
func ancestors(table []ProcessEntry, pid int) (chain []ProcessEntry) {
	byPID := make(map[int]ProcessEntry, len(table))
	for _, e := range table {
		byPID[e.PID] = e
	}
	at, ok := byPID[pid]
	for ok {
		delete(byPID, at.PID)
		parent, found := byPID[at.PPID]
		if ok = found && !spliced(parent, at); ok {
			chain = append(chain, parent)
			at = parent
		}
	}
	return chain
}
