// Copyright 2024 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xemu

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
)

// switchArgs matches struct xemu_switch_args: two userspace pointers that the
// module reads the initial register state from and writes the trap-point state
// back to. On arm64 the module reads user_pt_regs + tp_value (TPIDR_EL0) from
// regs; arch.Registers places TPIDR_EL0 immediately after the embedded
// PtraceRegs, so &Regs.PtraceRegs covers both.
type switchArgs struct {
	regs    *linux.PtraceRegs
	siginfo *linux.SignalInfo
}

// xemuSwitchToApp (declared per-arch in xemu_amd64.go / xemu_arm64.go) runs the
// application on the current thread until it traps, saving and restoring
// floating point state around the switch ioctl and releasing the P for the
// duration. It returns the raw ioctl result: 0 for a syscall, a positive signal
// number for a fault/signal, or a negative errno.

// Use go:linkname to call into the runtime so the blocking switch ioctl
// relinquishes its P, allowing other task goroutines to run. These are the
// same runtime entry points used by the kvm platform.

//go:linkname entersyscall runtime.entersyscall
func entersyscall()

//go:linkname exitsyscall runtime.exitsyscall
func exitsyscall()

// These forwarding functions must be nosplit because we must disallow
// preemption between entersyscall and exitsyscall, and the switch asm frame
// cannot be grown or moved.
//
// entersyscall (lazy P release, reclaimed by sysmon only if the switch blocks
// long) is used rather than entersyscallblock (eager P handoff): the switch
// ioctl usually returns fast because the application traps almost immediately,
// so eager handoff measured ~19% worse single-threaded and far worse under
// concurrency. This mirrors the kvm platform's choice.

//go:nosplit
func callEntersyscall() { entersyscall() }

//go:nosplit
func callExitsyscall() { exitsyscall() }

// beforeFork and afterFork bracket a raw fork in Go; they mask signals and
// suspend the runtime's fork-hostile bookkeeping. See ptrace/subprocess_unsafe.

//go:linkname beforeFork syscall.runtime_BeforeFork
func beforeFork()

//go:linkname afterFork syscall.runtime_AfterFork
func afterFork()

// mmap issues XEMU_MMAP on the address-space fd.
func (as *addressSpace) mmap(args *mmapArgs) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(as.fd), xemuMmap, uintptr(unsafe.Pointer(args))); errno != 0 {
		return errno
	}
	return nil
}

// munmap issues XEMU_MUNMAP on the address-space fd.
func (as *addressSpace) munmap(args *munmapArgs) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(as.fd), xemuMunmap, uintptr(unsafe.Pointer(args))); errno != 0 {
		return errno
	}
	return nil
}

// startDonor forks the donor helper process (see type donor). It shares the
// sentry's fd table (CLONE_FILES) so a sentry-created address-space fd is valid
// in the donor's forked grandchildren. It must run on a locked OS thread with a
// consistent runtime state, matching the beforeFork/afterFork contract.
//
//go:norace
func startDonor(fds [2]int, parentPid int) (*donor, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	beforeFork()
	pid, _, errno := unix.RawSyscall6(unix.SYS_CLONE, uintptr(unix.CLONE_FILES|unix.SIGCHLD), 0, 0, 0, 0, 0)
	if errno != 0 {
		afterFork()
		return nil, errno
	}
	if pid == 0 {
		// Donor process: signals stay blocked (from beforeFork) and it issues
		// only raw syscalls. Never returns.
		donorMain(uintptr(fds[1]), uintptr(parentPid))
	}
	afterFork()
	// fds[1] is used by the donor via the shared fd table; the sentry uses
	// fds[0]. Neither closes the other's end.
	return &donor{sock: fds[0]}, nil
}

// donorMain is the donor helper's request loop. It runs in a forked child with
// no working Go runtime, so it uses only raw syscalls and its own fixed stack:
// it must never allocate, grow the stack, or call into the runtime. Signals are
// blocked (inherited from beforeFork), so its syscalls are not interrupted.
//
//go:nosplit
//go:norace
func donorMain(sock, parentPid uintptr) {
	// Die when the sentry does. CLONE_FILES keeps the socket's peer end open in
	// the shared fd table for the sentry's whole life, so a read here never
	// reports EOF; PR_SET_PDEATHSIG is the real teardown (belt-and-braces with
	// the sandbox's process teardown). Re-check the parent did not already exit
	// in the window between the clone and here.
	unix.RawSyscall(unix.SYS_PRCTL, unix.PR_SET_PDEATHSIG, uintptr(unix.SIGKILL), 0)
	if ppid, _, _ := unix.RawSyscall(unix.SYS_GETPPID, 0, 0, 0); ppid != parentPid {
		unix.RawSyscall(unix.SYS_EXIT_GROUP, 0, 0, 0)
	}
	for {
		// msg[0:4] is the request sequence number (echoed in the reply);
		// msg[4:8] is the address-space fd on input, the bind status on output.
		var msg [8]byte
		n, _, _ := unix.RawSyscall(unix.SYS_READ, sock, uintptr(unsafe.Pointer(&msg[0])), 8)
		if n != 8 {
			// A healthy sentry never closes the socket; treat anything else as
			// fatal and exit rather than spin.
			unix.RawSyscall(unix.SYS_EXIT_GROUP, 0, 0, 0)
		}
		asfd := uintptr(uint32(msg[4]) | uint32(msg[5])<<8 | uint32(msg[6])<<16 | uint32(msg[7])<<24)

		// Fork a grandchild that binds its (small, copy-of-donor) mm and exits
		// with the bind errno as status.
		pid, _, cloneErrno := unix.RawSyscall6(unix.SYS_CLONE, uintptr(unix.SIGCHLD), 0, 0, 0, 0, 0)
		if pid == 0 {
			_, _, errno := unix.RawSyscall(unix.SYS_IOCTL, asfd, xemuBind, 0)
			unix.RawSyscall(unix.SYS_EXIT_GROUP, uintptr(errno), 0, 0)
		}

		var status uint32
		if cloneErrno != 0 {
			// No grandchild was forked, so report the clone errno rather than
			// waiting on a child that doesn't exist.
			status = uint32(cloneErrno)
		} else {
			var ws int32
			unix.RawSyscall6(unix.SYS_WAIT4, pid, uintptr(unsafe.Pointer(&ws)), 0, 0, 0, 0)
			if ws&0x7f != 0 {
				// Killed by a signal before it could report the bind result
				// (e.g. an OOM SIGKILL); WEXITSTATUS would be 0, a false
				// success. Report a transient error so the caller retries.
				status = uint32(unix.EAGAIN)
			} else {
				status = uint32(ws>>8) & 0xff // WEXITSTATUS
			}
		}
		// Reply: keep the echoed sequence in msg[0:4], overwrite the fd with the
		// status.
		msg[4], msg[5], msg[6], msg[7] = byte(status), byte(status>>8), byte(status>>16), byte(status>>24)
		unix.RawSyscall(unix.SYS_WRITE, sock, uintptr(unsafe.Pointer(&msg[0])), 8)
	}
}

// The module encodes the faulting access in the x86 page-fault error-code format
// in the siginfo on both arches (on arm64 it normalizes the ESR into these same
// bits), so the decode is arch-neutral. These are linux.X86_PF_INSTR/X86_PF_WRITE,
// spelled out because those constants are amd64-only in gVisor.
const (
	faultInstr = 0x10 // X86_PF_INSTR
	faultWrite = 0x02 // X86_PF_WRITE
)

// faultAccessType decodes the access type of a fault from the error code the
// module stores in the siginfo, matching systrap's sigErrorToAccessType.
func faultAccessType(si *linux.SignalInfo) hostarch.AccessType {
	code := hostarch.ByteOrder.Uint32(si.Fields[108:112])
	switch {
	case code&faultInstr != 0:
		return hostarch.AccessType{Execute: true}
	case code&faultWrite != 0:
		return hostarch.AccessType{Write: true}
	default:
		return hostarch.AccessType{Read: true}
	}
}
