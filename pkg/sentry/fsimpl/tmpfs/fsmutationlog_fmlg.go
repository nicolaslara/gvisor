// Copyright 2026 The gVisor Authors.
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

package tmpfs

import (
	"encoding/binary"
)

// FMLG ("File Mutation LoG") is the wire format emitted by FSMutationLogWrite. Rather than a
// coalesced state diff, it is an ordered journal of the operations that mutated the overlay
// upper: the consumer replays the records against an inode-keyed tree to reconstruct the
// upper's state.
//
// Records are keyed by inode number (which gVisor never reuses), so a rename is a single
// record that re-points one tree edge and structural ordering is the only invariant.
// Content (metadata + data layout) lives in NODESTATE records, which commute with the
// structural records, so they are emitted at the mutation site like them (one per dirtying
// op): the consumer upserts by inode, and the last NODESTATE of a generation wins.
//
// Wire format (all integers little-endian):
//
//	Header:  magic "FMLG" (4) | version u16 | flags u16 | rootIno u64 | generation u64
//	         flags: reserved, always 0 (every segment is an incremental delta against the
//	         consumer's cursor; there is no full-baseline segment)
//	Structural records (applied in stream order):
//	  kind CREATE (0): ino u64 | parentIno u64 | name(str) | ftype u8
//	                     [ftype==SYMLINK: target(str)] | [ftype==DEVICE: major u32 minor u32]
//	  kind RENAME (1): ino u64 | oldParentIno u64 | oldName(str) | newParentIno u64 | newName(str)
//	  kind UNLINK (2): ino u64 | parentIno u64 | name(str)
//
// Content record (order-independent; one per dirtying op at the mutation site):
//
//	  kind NODESTATE (3): ino u64 | mode u32 | uid u32 | gid u32 | mtimeSec i64 |
//	                      size u64 | nseg u32 | nseg×(start u64 end u64 value u64) |
//	                      nxattr u32 | nxattr×(key(str) val(bytes))
//
//	str = u32 len | bytes ;  bytes = u32 len | bytes
const (
	fmlgMagic   = "FMLG"
	fmlgVersion = uint16(1)

	// fmlgHeaderSize is the encoded size of the fixed header (see fmlgHeader): magic (4) +
	// version u16 (2) + flags u16 (2) + rootIno u64 (8) + generation u64 (8). Structural
	// records begin at this offset in the log file so the header can be written last (its
	// generation is known only at drain).
	fmlgHeaderSize = 4 + 2 + 2 + 8 + 8
)

const (
	fmlgKindCreate uint8 = iota
	fmlgKindRename
	fmlgKindUnlink
	fmlgKindNodeState
)

// File types carried by a CREATE record. These distinguish the structural identity of a
// node; the mutable metadata travels in NODESTATE.
const (
	fmlgTypeReg uint8 = iota
	fmlgTypeDir
	fmlgTypeSymlink
	fmlgTypeDevice
)

// Low-level little-endian appenders. They build records into a reused scratch slice so a
// mutation site can append with no allocation in the common case.

func fmlgU8(b []byte, v uint8) []byte   { return append(b, v) }
func fmlgU32(b []byte, v uint32) []byte { return binary.LittleEndian.AppendUint32(b, v) }
func fmlgU64(b []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(b, v) }
func fmlgI64(b []byte, v int64) []byte  { return binary.LittleEndian.AppendUint64(b, uint64(v)) }
func fmlgStr(b []byte, s string) []byte { b = fmlgU32(b, uint32(len(s))); return append(b, s...) }
func fmlgBytes(b []byte, v []byte) []byte {
	b = fmlgU32(b, uint32(len(v)))
	return append(b, v...)
}

// fmlgFtype reports the CREATE ftype for in, or ok=false for types the snapshot does not
// materialize (named pipes, sockets), which are not journaled.
func fmlgFtype(in *inode) (uint8, bool) {
	switch in.impl.(type) {
	case *regularFile:
		return fmlgTypeReg, true
	case *directory:
		return fmlgTypeDir, true
	case *symlink:
		return fmlgTypeSymlink, true
	case *deviceFile:
		return fmlgTypeDevice, true
	default:
		return 0, false
	}
}

// fmlgHeader appends the FMLG header; the flags field is reserved and written as 0.
func fmlgHeader(b []byte, rootIno, generation uint64) []byte {
	b = append(b, fmlgMagic...)
	b = binary.LittleEndian.AppendUint16(b, fmlgVersion)
	b = binary.LittleEndian.AppendUint16(b, 0) // flags
	b = fmlgU64(b, rootIno)
	b = fmlgU64(b, generation)
	return b
}

// fmlgAppendCreate appends a CREATE record for child (already inserted under name into a
// parent with inode number parentIno). It reads only immutable structural attributes
// (ftype, symlink target, device numbers), all safe under filesystem.mu.
//
// Preconditions: filesystem.mu locked; child not a pipe/socket (caller checked ftype).
func fmlgAppendCreate(b []byte, parentIno uint64, name string, child *dentry, ftype uint8) []byte {
	in := child.inode
	b = fmlgU8(b, fmlgKindCreate)
	b = fmlgU64(b, in.ino)
	b = fmlgU64(b, parentIno)
	b = fmlgStr(b, name)
	b = fmlgU8(b, ftype)
	switch impl := in.impl.(type) {
	case *symlink:
		b = fmlgStr(b, impl.target)
	case *deviceFile:
		b = fmlgU32(b, impl.major)
		b = fmlgU32(b, impl.minor)
	}
	return b
}

// fmlgAppendRename appends a RENAME record moving ino from (oldParentIno, oldName) to
// (newParentIno, newName).
func fmlgAppendRename(b []byte, ino, oldParentIno uint64, oldName string, newParentIno uint64, newName string) []byte {
	b = fmlgU8(b, fmlgKindRename)
	b = fmlgU64(b, ino)
	b = fmlgU64(b, oldParentIno)
	b = fmlgStr(b, oldName)
	b = fmlgU64(b, newParentIno)
	b = fmlgStr(b, newName)
	return b
}

// fmlgAppendUnlink appends an UNLINK record removing the (parentIno, name) edge.
func fmlgAppendUnlink(b []byte, ino, parentIno uint64, name string) []byte {
	b = fmlgU8(b, fmlgKindUnlink)
	b = fmlgU64(b, ino)
	b = fmlgU64(b, parentIno)
	b = fmlgStr(b, name)
	return b
}

// fmlgAppendNodeState appends a NODESTATE record with in's current metadata, regular-file
// data layout, and xattrs. size/segments are emitted only for regular files; nlink is
// omitted deliberately — the consumer's replayed edge set is authoritative (a regular
// file's nlink is its link count), and a symlink's size is derived from the CREATE
// record's target.
//
// Preconditions: the kernel is paused and quiesced (so in's fields are stable), or the
// caller otherwise guarantees no concurrent mutation of in.
func fmlgAppendNodeState(b []byte, in *inode) []byte {
	b = fmlgU8(b, fmlgKindNodeState)
	b = fmlgU64(b, in.ino)
	b = fmlgU32(b, in.mode.Load())
	b = fmlgU32(b, in.uid.Load())
	b = fmlgU32(b, in.gid.Load())
	b = fmlgI64(b, in.mtime.Load()/1e9) // seconds, matching the tar path
	if rf, ok := in.impl.(*regularFile); ok {
		rf.dataMu.RLock()
		b = fmlgU64(b, rf.size.RacyLoad())
		nsegAt := len(b)
		b = fmlgU32(b, 0) // segment count placeholder, patched below
		var nseg uint32
		for seg := rf.data.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			b = fmlgU64(b, seg.Start())
			b = fmlgU64(b, seg.End())
			b = fmlgU64(b, seg.Value())
			nseg++
		}
		rf.dataMu.RUnlock()
		binary.LittleEndian.PutUint32(b[nsegAt:], nseg)
	} else {
		// Non-regular files have no content channel; their size field stays 0 (display-only).
		b = fmlgU64(b, 0) // size
		b = fmlgU32(b, 0) // nseg
	}
	xattrs := in.xattrs.RawXattrs()
	b = fmlgU32(b, uint32(len(xattrs)))
	for k, v := range xattrs {
		b = fmlgStr(b, k)
		b = fmlgBytes(b, []byte(v))
	}
	return b
}
