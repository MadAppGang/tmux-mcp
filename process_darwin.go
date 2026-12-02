//go:build darwin

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// processStartTime is when a process started, as wall-clock time.
func processStartTime(pid int) (time.Time, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	if int(kp.Proc.P_pid) != pid || kp.Proc.P_starttime.Sec <= 0 {
		return time.Time{}, fmt.Errorf("no start time is recorded for process %d", pid)
	}
	t := kp.Proc.P_starttime
	return time.Unix(t.Sec, int64(t.Usec)*1000), nil
}

// SSLEEP is the macOS process state for interruptible sleep (waiting).
const pStatSleep = 2

// fillPaneState populates state using macOS sysctl kernel proc information.
func fillPaneState(_ context.Context, state *PaneState) error {
	panePID := state.PanePID

	// Fetch the kinfo_proc for the pane's shell PID.
	shellKP, err := unix.SysctlKinfoProc("kern.proc.pid", panePID)
	if err != nil {
		return fmt.Errorf("sysctl kern.proc.pid %d: %w", panePID, err)
	}

	// Determine alive status: process state != SZOMB (4) and != SDEAD (8).
	state.IsAlive = shellKP.Proc.P_stat != 4 && shellKP.Proc.P_stat != 8

	// Tpgid is the terminal foreground process group ID.
	tpgid := int(shellKP.Eproc.Tpgid)
	// Pgrp is the shell's own process group.
	shellPGRP := int(shellKP.Eproc.Pgid)

	// Fetch all processes in the foreground process group.
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", tpgid)
	if err != nil {
		// Fall back to the shell process itself.
		state.ForegroundPID = panePID
		state.ForegroundCmd = commFromKP(shellKP)
		// Heuristic: shell is waiting for input when tpgid == shell's own pgrp
		// and the shell is in interruptible sleep.
		state.WaitingForInput = tpgid == shellPGRP && shellKP.Proc.P_stat == pStatSleep
		return nil
	}

	members := make([]procInfo, 0, len(procs))
	for i := range procs {
		kp := &procs[i]
		members = append(members, procInfo{PID: int(kp.Proc.P_pid), Comm: commFromKP(kp)})
	}
	fgPID, fgCmd := foregroundOfGroup(members, tpgid)

	if fgPID == 0 {
		fgPID = panePID
		fgCmd = commFromKP(shellKP)
	}

	state.ForegroundPID = fgPID
	state.ForegroundCmd = fgCmd

	// Determine if waiting for input using two complementary signals:
	//
	// 1. Wmesg == "ttyin": kernel sets this when a process is blocked in
	//    n_tty_read (waiting for terminal input). Works for some processes.
	//
	// 2. Structural heuristic: the foreground process group is in
	//    interruptible sleep (P_stat == S). This covers two cases:
	//    a. tpgid == shell's own pgrp: no child has seized the terminal —
	//       the shell itself is at a readline/select prompt.
	//    b. tpgid != shell's own pgrp: a child process (e.g. `cat`) has
	//       seized the terminal and is blocked waiting for terminal input.
	//    Modern macOS suppresses the Wmesg field so this sleep-state check
	//    is the most reliable cross-process signal available.
	for i := range procs {
		if wmesgIsInput(&procs[i]) {
			state.WaitingForInput = true
			return nil
		}
	}
	// Structural heuristic: any foreground process in interruptible sleep
	// indicates the terminal is blocked (idle shell prompt or a process
	// waiting on stdin such as `cat`).
	for i := range procs {
		if procs[i].Proc.P_stat == pStatSleep {
			state.WaitingForInput = true
			return nil
		}
	}
	// Final fallback: shell itself is sleeping with no child process group.
	state.WaitingForInput = shellKP.Proc.P_stat == pStatSleep
	return nil
}

// processUIDs returns the real and effective uid of pid.
//
// macOS has no /proc, so the route is the same sysctl this file already uses for
// process state: kern.proc.pid yields a kinfo_proc whose Eproc carries both
// credentials. Pcred.P_ruid is the REAL uid — the login identity, which a setuid
// binary does not change — and Ucred.Uid is the EFFECTIVE one, which is what the
// kernel actually tests on an access check.
//
// Both are returned, and the caller is expected to require both to match,
// because a process that dropped one but not the other is not a process we may
// type into: our keystrokes would execute under whichever identity the shell
// restores, and that is not a coin the server gets to flip on the user's behalf.
//
// -1 is returned with the error rather than 0 so that a caller which ignores the
// error cannot accidentally match root. See process_other.go.
func processUIDs(pid int) (real, effective int, err error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return -1, -1, fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	return int(kp.Eproc.Pcred.P_ruid), int(kp.Eproc.Ucred.Uid), nil
}

// commFromKP extracts the command name from a kinfo_proc.
func commFromKP(kp *unix.KinfoProc) string {
	// P_comm is [MAXCOMLEN+1]int8 — convert to string.
	b := kp.Proc.P_comm[:]
	var out []byte
	for _, c := range b {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	return strings.TrimSpace(string(out))
}

// wmesgIsInput returns true when the kernel wait message indicates the process
// is blocked reading from a tty (the "ttyin" wait channel on macOS).
func wmesgIsInput(kp *unix.KinfoProc) bool {
	b := kp.Eproc.Wmesg[:]
	var out []byte
	for _, c := range b {
		if c == 0 {
			break
		}
		out = append(out, byte(c))
	}
	wmesg := strings.TrimSpace(string(out))
	return wmesg == "ttyin" || strings.HasPrefix(wmesg, "ttyin")
}

// processStartValue is when a process started, as the kernel records it:
// kinfo_proc's p_starttime, written as its seconds and microseconds. It is
// returned raw and only ever compared, never converted. A pid the kernel does
// not report, or reports for another process, is an error.
func processStartValue(pid int) (string, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	if int(kp.Proc.P_pid) != pid || kp.Proc.P_starttime.Sec <= 0 {
		return "", fmt.Errorf("no start time is recorded for process %d", pid)
	}
	t := kp.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), nil
}
