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

#include "funcdata.h"
#include "textflag.h"

#define SYS_IOCTL	16
#define XEMU_SWITCH	0x7813

// FPOP moves FPU state between registers and the buffer at PTR, selecting the
// (masked by xcr0) xsave-family form when useXsave is set, otherwise the fxsave
// form. XOP/FXOP are the ModR/M bytes that pick the direction: XSAVE64 $0x27 /
// FXSAVE64 $0x07 to save, XRSTOR64 $0x2f / FXRSTOR64 $0x0f to restore. FX and
// DONE must be labels unique to the call site.
#define FPOP(PTR, XOP, FXOP, FX, DONE)			\
	MOVQ	useXsave+32(FP), AX;			\
	TESTQ	AX, AX;					\
	JZ	FX;					\
	MOVQ	PTR, DI;				\
	MOVL	xcr0+40(FP), AX;			\
	MOVL	xcr0+44(FP), DX;			\
	BYTE $0x48; BYTE $0x0f; BYTE $0xae; BYTE XOP;	\
	JMP	DONE;					\
FX:							\
	MOVQ	PTR, DI;				\
	BYTE $0x48; BYTE $0x0f; BYTE $0xae; BYTE FXOP;	\
DONE:

#define FPSAVE(PTR, FX, DONE)  FPOP(PTR, $0x27, $0x07, FX, DONE)
#define FPRSTOR(PTR, FX, DONE) FPOP(PTR, $0x2f, $0x0f, FX, DONE)

// xemuSwitchToApp runs the application on the current thread until it traps.
//
// The XEMU module only swaps general-purpose registers and the fs/gs base, so
// this routine saves the sentry's floating point state into sentryFP and loads
// the application's from guestFP before the switch, then reverses this after.
// All of this happens with no intervening Go code so that neither the sentry's
// nor the application's FPU state is clobbered. callEntersyscall relinquishes
// the P so other task goroutines can run while the application executes.
//
// func xemuSwitchToApp(asfd uintptr, args *switchArgs, guestFP, sentryFP *byte, useXsave uintptr, xcr0 uint64) uintptr
TEXT ·xemuSwitchToApp(SB), NOSPLIT, $16-56
	// The 16-byte local frame holds only the (non-pointer) syscall result; the
	// GC may scan this goroutine while it is parked in the switch ioctl, so the
	// locals must be declared pointer-free or stack scanning throws "missing
	// stackmap".
	NO_LOCAL_POINTERS
	CALL	·callEntersyscall(SB)

	FPSAVE(sentryFP+24(FP), sentrySaveFx, sentrySaveDone)  // save sentry state
	FPRSTOR(guestFP+16(FP), guestLoadFx, guestLoadDone)    // load app state

	// ioctl(asfd, XEMU_SWITCH, args): runs the application until it traps.
	MOVQ	asfd+0(FP), DI
	MOVQ	$XEMU_SWITCH, SI
	MOVQ	args+8(FP), DX
	MOVQ	$SYS_IOCTL, AX
	SYSCALL
	MOVQ	AX, 8(SP)	// save result across FPU restore + callExitsyscall

	FPSAVE(guestFP+16(FP), guestSaveFx, guestSaveDone)     // save app state
	FPRSTOR(sentryFP+24(FP), sentryRstorFx, sentryRstorDone) // restore sentry

	CALL	·callExitsyscall(SB)
	MOVQ	8(SP), AX
	MOVQ	AX, ret+48(FP)
	RET
