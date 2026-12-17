package task

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const psLookupTimeout = 2 * time.Second

type procEntry struct {
	pid  int
	ppid int
	pgid int
}

// killProcessTree terminates rootPID, its process group, and every descendant
// process (including children that called setsid or setpgid to start a new
// session/process group). It freezes the tree with SIGSTOP first, re-scans once
// for any children forked mid-signal, then sends SIGKILL to every discovered
// process group and PID.
func killProcessTree(rootPID int) error {
	if rootPID <= 1 {
		return nil
	}

	myPID := os.Getpid()
	myPGID := syscall.Getpgrp()

	pids := map[int]struct{}{rootPID: {}}
	pgids := map[int]struct{}{rootPID: {}}

	collect := func() {
		entries, err := listProcesses()
		if err != nil {
			return
		}
		foundPIDs, foundPGIDs := descendantSet(entries, rootPID, myPID, myPGID)
		for pid := range foundPIDs {
			pids[pid] = struct{}{}
		}
		for pgid := range foundPGIDs {
			pgids[pgid] = struct{}{}
		}
	}

	// Pass 1: discover and freeze the tree so no process can fork new children.
	collect()
	_ = signalTargets(pgids, pids, myPID, myPGID, syscall.SIGSTOP)

	// Pass 2: catch any child forked before SIGSTOP took effect.
	collect()

	// Pass 3: SIGKILL every process group and individual PID. SIGKILL cannot be
	// caught, blocked, or ignored, and immediately terminates stopped processes.
	return signalTargets(pgids, pids, myPID, myPGID, syscall.SIGKILL)
}

func listProcesses() ([]procEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psLookupTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,pgid=").Output()
	if err != nil {
		return nil, err
	}
	return parseProcessTable(out), nil
}

func parseProcessTable(raw []byte) []procEntry {
	var entries []procEntry
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		fields := strings.Fields(string(line))
		if len(fields) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || pid <= 1 {
			continue
		}
		entries = append(entries, procEntry{
			pid:  pid,
			ppid: ppid,
			pgid: pgid,
		})
	}
	return entries
}

// descendantSet finds every process descended from rootPID or belonging to any
// process group owned by rootPID or its descendants, strictly excluding myPID
// and myPGID.
func descendantSet(entries []procEntry, rootPID, myPID, myPGID int) (map[int]struct{}, map[int]struct{}) {
	byParent := make(map[int][]procEntry, len(entries))
	byPGID := make(map[int][]procEntry, len(entries))
	pgidOf := make(map[int]int, len(entries))

	for _, e := range entries {
		byParent[e.ppid] = append(byParent[e.ppid], e)
		byPGID[e.pgid] = append(byPGID[e.pgid], e)
		pgidOf[e.pid] = e.pgid
	}

	pids := make(map[int]struct{})
	pgids := make(map[int]struct{})
	var queue []int

	enqueuePID := func(pid int) {
		if pid <= 1 || pid == myPID {
			return
		}
		if _, seen := pids[pid]; seen {
			return
		}
		pids[pid] = struct{}{}
		queue = append(queue, pid)
	}
	addPGID := func(pgid int) {
		if pgid <= 1 || pgid == myPGID {
			return
		}
		if _, seen := pgids[pgid]; seen {
			return
		}
		pgids[pgid] = struct{}{}
		for _, member := range byPGID[pgid] {
			enqueuePID(member.pid)
		}
	}

	enqueuePID(rootPID)
	addPGID(rootPID)
	if pg, ok := pgidOf[rootPID]; ok {
		addPGID(pg)
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range byParent[cur] {
			enqueuePID(child.pid)
			addPGID(child.pgid)
		}
	}

	return pids, pgids
}

func signalTargets(pgids, pids map[int]struct{}, myPID, myPGID int, sig syscall.Signal) error {
	var errs []error
	for pgid := range pgids {
		if pgid <= 1 || pgid == myPGID {
			continue
		}
		if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, err)
		}
	}
	for pid := range pids {
		if pid <= 1 || pid == myPID {
			continue
		}
		if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
