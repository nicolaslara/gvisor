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

//go:build amd64
// +build amd64

package xemu

import (
	"bytes"
	"os"

	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch/fpu"
)

// maxUserAddr is the first address that may not be used by applications: the
// x86-64 user address ceiling TASK_SIZE_MAX, which is itself 2^47 - PAGE_SIZE.
const maxUserAddr = 0x00007ffffffff000

// archInit derives the FP save/restore mode from the host CPU and warns if the
// host maps a vsyscall page.
func (x *XEMU) archInit() {
	fpu.InitHostState()
	fs := cpuid.HostFeatureSet()
	x.useXsave = fs.UseXsave()
	x.xcr0Mask = fs.ValidXCR0Mask()

	// The application runs in a real host mm, so a host vsyscall page (if the
	// kernel mapped one) is directly reachable and services the legacy
	// gettimeofday/time/getcpu entry points without a trap, bypassing sentry
	// mediation. XEMU requires the host booted with vsyscall=none; warn if not.
	if vsyscallMapped() {
		log.Warningf("xemu: host vsyscall page is mapped; boot with vsyscall=none or applications will bypass the sentry for legacy vsyscalls")
	}
}

// vsyscallMapped reports whether the host kernel maps a vsyscall page (i.e. it
// was not booted vsyscall=none). It fails open: an unreadable maps file yields
// false, since the check is advisory.
func vsyscallMapped() bool {
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return false
	}
	return bytes.Contains(maps, []byte("[vsyscall]"))
}

// xemuSwitchToApp is the amd64 switch: the module swaps only general-purpose
// registers and the fs/gs base, so the asm saves/restores x87/SSE/AVX state
// (XSAVE when useXsave, else FXSAVE, masked by xcr0) around the ioctl.
//
//go:noescape
func xemuSwitchToApp(asfd uintptr, args *switchArgs, guestFP, sentryFP *byte, useXsave uintptr, xcr0 uint64) uintptr

// switchToApp runs the application until it traps, restoring its FPU state and
// saving the sentry's.
func (c *context) switchToApp(asfd uintptr, args *switchArgs, fp *fpu.State) uintptr {
	return xemuSwitchToApp(asfd, args, fp.BytePointer(), c.sentryFPRegs.BytePointer(),
		boolToUintptr(c.xemu.useXsave), c.xemu.xcr0Mask)
}

func boolToUintptr(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}
