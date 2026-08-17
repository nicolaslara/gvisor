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
	"fmt"
	"runtime"
	"time"

	"golang.org/x/sys/unix"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hosttid"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/arch/fpu"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/interrupt"
)

// context is a platform.Context backed by XEMU. A context corresponds to a
// single application thread; it is only ever switched by one task goroutine at
// a time.
type context struct {
	platform.NoCPUNumbers

	// xemu is the owning platform.
	xemu *XEMU

	// signalInfo is the signal info populated by the module on a fault or
	// signal return. It is also passed by pointer to the switch ioctl.
	signalInfo linux.SignalInfo

	// interrupt is used to translate platform.Context.Interrupt into a
	// XEMU_INTERRUPT ioctl targeting the switching thread.
	interrupt interrupt.Forwarder

	// sentryFPRegs holds the sentry's floating point state while the
	// application runs. The module does not preserve FPU state, so the switch
	// asm saves the sentry's state here and restores the application's, then
	// reverses this on return.
	sentryFPRegs fpu.State

	// tid is the host thread ID currently blocked in a switch ioctl for this
	// context, or 0. It is read by NotifyInterrupt on another goroutine.
	tid atomicbitops.Uint64
}

// Switch implements platform.Context.Switch.
func (c *context) Switch(ctx pkgcontext.Context, mm platform.MemoryManager, ac *arch.Context64, cpu int32) (*linux.SignalInfo, hostarch.AccessType, error) {
	as := mm.AddressSpace().(*addressSpace)
	// arch.Registers embeds linux.PtraceRegs with identical layout to the
	// kernel's struct user_regs_struct, which is what the module reads/writes.
	regs := &ac.StateData().Regs.PtraceRegs
	fp := ac.FloatingPointData()

	// The switch runs the application on this OS thread with its mm swapped in,
	// so the thread must stay fixed for the duration and for interrupts to
	// target the right tid.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c.tid.Store(hosttid.Current())

	if !c.interrupt.Enable(c) {
		// Already interrupted before we started.
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	}

	args := switchArgs{
		regs:    regs,
		siginfo: &c.signalInfo,
	}
	ret := c.switchToApp(uintptr(as.fd), &args, fp)
	// Clear tid before Disable so that an in-progress NotifyInterrupt bounce
	// (which holds the interrupt lock) sees the switch has returned and stops
	// re-arming, letting Disable acquire the lock.
	c.tid.Store(0)
	c.interrupt.Disable()

	r := int64(ret)
	switch {
	case r == 0:
		// The application made a system call; its number and arguments are now
		// in regs (orig_rax = number, rax = -ENOSYS).
		return nil, hostarch.NoAccess, nil
	case r > 0:
		// The application took a signal; r is the signal number and signalInfo
		// has been populated.
		c.signalInfo.Signo = int32(r)
		// Only SIGSEGV is treated as a potentially recoverable page fault that
		// the sentry should try to handle by mapping in a page. Other signals,
		// including SIGBUS (e.g. accessing a file mapping beyond a truncated
		// end), are real faults that must be delivered to the application; a
		// non-empty access type here would make the sentry loop forever trying
		// to map an unmappable page.
		at := hostarch.NoAccess
		if linux.Signal(r) == linux.SIGSEGV {
			at = faultAccessType(&c.signalInfo)
		}
		return &c.signalInfo, at, platform.ErrContextSignal
	default:
		switch errno := unix.Errno(-r); errno {
		case unix.EINTR:
			return nil, hostarch.NoAccess, platform.ErrContextInterrupt
		default:
			return nil, hostarch.NoAccess, &platform.ContextError{
				Err:   fmt.Errorf("xemu switch failed: %v", errno),
				Errno: errno,
			}
		}
	}
}

// interruptRetryMin and interruptRetryMax bound the backoff between
// XEMU_INTERRUPT re-arms in NotifyInterrupt.
const (
	interruptRetryMin = 20 * time.Microsecond
	interruptRetryMax = 256 * time.Microsecond
)

// NotifyInterrupt implements interrupt.Receiver.NotifyInterrupt. It is called
// on a goroutine other than the one blocked in Switch.
//
// A lone XEMU_INTERRUPT can be lost: if it arrives before the switch ioctl has
// bound its context in the module (the target is momentarily between Enable and
// the parked ioctl), the module's interrupt work finds no active context and
// drops it, and the single-shot Forwarder never re-fires. Re-arm until the
// switch returns (c.tid becomes 0), like the kvm platform's bounce loop.
//
// Only the tiny Enable->bind_context window needs covering -- the first arm's
// task_work already delivers at the target's next kernel entry. So the delay
// starts short and backs off: short retries close the race and, because this
// holds the interrupt lock that Switch's Disable waits on, promptly observe a
// fast EINTR return instead of taxing it up to a full tick; the backoff then
// caps re-arm churn while a compute-bound application runs to its next tick.
func (c *context) NotifyInterrupt() {
	delay := interruptRetryMin
	for {
		tid := c.tid.Load()
		if tid == 0 {
			return
		}
		// XEMU_INTERRUPT forces the target thread's in-progress switch ioctl to
		// return EINTR. It is a no-op if the thread is not currently switched.
		unix.Syscall(unix.SYS_IOCTL, uintptr(c.xemu.deviceFile.FD()), xemuInterrupt, uintptr(tid))
		// The switch may have returned already; re-check before sleeping so a
		// fast EINTR return does not wait out the backoff (Switch's Disable is
		// blocked on the interrupt lock this holds).
		if c.tid.Load() == 0 {
			return
		}
		time.Sleep(delay)
		if delay < interruptRetryMax {
			delay *= 2
		}
	}
}

// Interrupt implements platform.Context.Interrupt.
func (c *context) Interrupt() {
	c.interrupt.NotifyInterrupt()
}

// Release implements platform.Context.Release.
func (c *context) Release() {}

// FullStateChanged implements platform.Context.FullStateChanged.
func (c *context) FullStateChanged() {}

// PullFullState implements platform.Context.PullFullState.
func (c *context) PullFullState(as platform.AddressSpace, ac *arch.Context64) error {
	return nil
}

// Preempt implements platform.Context.Preempt.
func (c *context) Preempt() {}

// PrepareSleep implements platform.Context.PrepareSleep.
func (c *context) PrepareSleep() {}

// PrepareUninterruptibleSleep implements
// platform.Context.PrepareUninterruptibleSleep.
func (c *context) PrepareUninterruptibleSleep() {}

// PrepareStop implements platform.Context.PrepareStop.
func (c *context) PrepareStop() {}

// PrepareExecve implements platform.Context.PrepareExecve.
func (c *context) PrepareExecve() {}

// PrepareExit implements platform.Context.PrepareExit.
func (c *context) PrepareExit() {}
