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
	"errors"
	"os"
	"testing"
)

// This file exercises the mutation log (fsmutationlog.go / fsmutationlog_fmlg.go). It
// reuses the fsIndexTest harness, which issues real tmpfs operations, then replays each
// emitted FMLG segment into an inode-keyed tree exactly as the modal-runtime consumer
// will -- so the tests validate both the wire format and the replay semantics. Unlike the
// FFIX index (a coalesced state diff), the log is replayed cumulatively: assertions are
// on the reconstructed upper, so a deleted path is simply absent (not a whiteout), and
// only overlay whiteout devices flatten to whiteouts.

// TestFSMutationLogBaseline checks that the first segment -- an ordinary incremental drain
// of the log accumulated since filesystem creation -- still reconstructs the whole tree.
func TestFSMutationLogBaseline(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f1", "a")
	fs.put("f2", "b")
	fs.mkdirAll("d")
	fs.put("d/g", "c")

	base := fs.writeLog(0, st)
	base.wantPresent("./f1", "./f2", "./d", "./d/g")
}

// TestFSMutationLogInterleavedRenameRecreate is the motivating example: within one
// interval, write into a directory, rename it away, recreate a fresh directory at the old
// name, and write into that. Replaying the ordered log must land every entry at its final
// path -- the case that forces the FFIX index into subtree-flattening + tombstone
// suppression, here handled by construction.
func TestFSMutationLogInterleavedRenameRecreate(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	// Baseline: d1 with a prior child.
	fs.mkdirAll("d1")
	fs.put("d1/a", "a")
	base := fs.writeLog(0, st)
	base.wantPresent("./d1", "./d1/a")

	// write d1/y ; mv d1 d2 ; mkdir d1 ; write d1/x
	fs.put("d1/y", "y")
	fs.rename("d1", "d2")
	fs.mkdirAll("d1")
	fs.put("d1/x", "x")

	delta := fs.writeLog(base.gen, st)
	// The prior subtree moved wholesale to d2; a fresh d1 holds only x.
	delta.wantPresent("./d2", "./d2/a", "./d2/y", "./d1", "./d1/x")
	delta.wantAbsent("./d1/a", "./d1/y")
}

// TestFSMutationLogRenameDirectoryWithChild renames a directory holding a nested subtree.
// A single RENAME record re-points one edge; replay moves the whole subtree, so every
// descendant reappears at its new path with no per-descendant records.
func TestFSMutationLogRenameDirectoryWithChild(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.mkdirAll("d1/sub")
	fs.put("d1/x", "data")
	fs.put("d1/sub/y", "data")
	base := fs.writeLog(0, st)
	base.wantPresent("./d1", "./d1/x", "./d1/sub", "./d1/sub/y")

	fs.rename("d1", "d2")

	delta := fs.writeLog(base.gen, st)
	delta.wantPresentOnce("./d2", "./d2/x", "./d2/sub", "./d2/sub/y")
	delta.wantAbsent("./d1", "./d1/x", "./d1/sub", "./d1/sub/y")
}

// TestFSMutationLogDeleteRecreate deletes and recreates a path in one interval. The log
// records UNLINK then CREATE; replay ends with the fresh file present and no whiteout.
func TestFSMutationLogDeleteRecreate(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "v0")
	base := fs.writeLog(0, st)
	base.wantPresent("./f")

	fs.delete("f")
	fs.put("f", "v1")

	delta := fs.writeLog(base.gen, st)
	delta.wantPresentOnce("./f")
	delta.wantNoWhiteout("./f")
}

// TestFSMutationLogUnlinkIsAbsent checks that a plain deletion leaves the path absent (the
// log has no tombstones -- an UNLINK just drops the edge).
func TestFSMutationLogUnlinkIsAbsent(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("keep", "x")
	fs.put("gone", "x")
	base := fs.writeLog(0, st)
	base.wantPresent("./keep", "./gone")

	fs.delete("gone")
	delta := fs.writeLog(base.gen, st)
	delta.wantPresent("./keep")
	delta.wantAbsent("./gone")
	delta.wantNoWhiteout("./gone")
}

// TestFSMutationLogRenameOverExisting renames a over an existing b. Replay drops the
// replaced b and moves a into its place; b holds a's content and a is absent.
func TestFSMutationLogRenameOverExisting(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("a", "a-data")
	fs.put("b", "b-data")
	base := fs.writeLog(0, st)
	base.wantPresent("./a", "./b")

	fs.rename("a", "b")

	delta := fs.writeLog(base.gen, st)
	delta.wantPresentOnce("./b")
	delta.wantAbsent("./a")
}

// TestFSMutationLogRenameAcrossDirectories moves a file between directories.
func TestFSMutationLogRenameAcrossDirectories(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.mkdirAll("src")
	fs.mkdirAll("dst")
	fs.put("src/f", "data")
	base := fs.writeLog(0, st)
	base.wantPresent("./src", "./dst", "./src/f")

	fs.rename("src/f", "dst/f")

	delta := fs.writeLog(base.gen, st)
	delta.wantPresentOnce("./dst/f")
	delta.wantAbsent("./src/f")
}

// TestFSMutationLogWhiteoutDevice checks the overlay `mv` case: renaming the upper file
// and dropping a whiteout device at the origin flattens to a live entry at the new path
// and exactly one whiteout at the old.
func TestFSMutationLogWhiteoutDevice(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "data")
	base := fs.writeLog(0, st)
	base.wantPresent("./f")

	fs.rename("f", "g")
	fs.whiteout("f")

	delta := fs.writeLog(base.gen, st)
	delta.wantPresentOnce("./g")
	delta.wantWhiteoutOnce("./f")
}

// TestFSMutationLogEntryKinds puts one of every journaled kind into a segment and checks
// they all round-trip through replay (this also confirms the CREATE tail encodings for
// symlink target and device numbers parse correctly).
func TestFSMutationLogEntryKinds(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("reg", "data")
	fs.mkdirAll("dir")
	fs.symlink("sym", "reg")
	fs.hardlink("reg", "hard") // second name for reg's inode

	base := fs.writeLog(0, st)
	base.wantPresent("./reg", "./dir", "./sym", "./hard")
}

// TestFSMutationLogGenerationMismatchFails checks that asking for changes since a
// generation the log never handed out fails (there is no full baseline to resync from), and
// that a correctly-cursored drain still succeeds afterwards.
func TestFSMutationLogGenerationMismatchFails(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("a", "a")
	base := fs.writeLog(0, st)

	fs.put("b", "b")

	if _, _, err := FSMutationLogWrite(fs.ctx, fs.fs, base.gen+999); err == nil {
		t.Fatalf("FSMutationLogWrite(sinceGen=%d): got nil error, want a mismatch error", base.gen+999)
	}
	// The rejected drain consumed nothing: the matching one succeeds.
	delta := fs.writeLog(base.gen, st)
	delta.wantPresent("./b")
}

// TestFSMutationLogOverflowFails checks the memory bound: once a generation buffers more
// than the cap, the log fails permanently -- the drain and every later drain return
// ErrMutationLogOverflowed and appending stops, so the consumer must fall back.
func TestFSMutationLogOverflowFails(t *testing.T) {
	orig := logBufCap
	logBufCap = 400 // a handful of CREATE+NODESTATE pairs overflow the cap
	t.Cleanup(func() { logBufCap = orig })

	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("seed", "x")
	base := fs.writeLog(0, st)

	for _, name := range []string{"a", "b", "c", "d", "e"} {
		fs.put(name, "x")
	}

	if _, _, err := FSMutationLogWrite(fs.ctx, fs.fs, base.gen); !errors.Is(err, ErrMutationLogOverflowed) {
		t.Fatalf("FSMutationLogWrite after overflow: got %v, want ErrMutationLogOverflowed", err)
	}
	// The failure is terminal: appends are dropped and drains keep failing.
	fs.put("f", "x")
	if _, _, err := FSMutationLogWrite(fs.ctx, fs.fs, base.gen); !errors.Is(err, ErrMutationLogOverflowed) {
		t.Fatalf("FSMutationLogWrite after terminal failure: got %v, want ErrMutationLogOverflowed", err)
	}
}

// TestFSMutationLogMmapReemitsNodeState checks the mmap gap: a file with a live writable
// shared mapping bypasses the write path, so the log forces a fresh NODESTATE for it on
// every delta while the mapping is live, once more after unmap, and not after that.
func TestFSMutationLogMmapReemitsNodeState(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("db", "seed")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("db")

	m := fs.mapWritable("db")
	first := fs.writeLog(base.gen, st)
	if st.nodeStates[ino] == 0 {
		t.Errorf("mapped file: no NODESTATE re-emitted in first delta")
	}
	second := fs.writeLog(first.gen, st)
	if st.nodeStates[ino] == 0 {
		t.Errorf("mapped file: no NODESTATE re-emitted in second delta")
	}

	m.unmap()
	final := fs.writeLog(second.gen, st)
	if st.nodeStates[ino] == 0 {
		t.Errorf("unmapped file: expected one final NODESTATE")
	}
	fs.writeLog(final.gen, st)
	if st.nodeStates[ino] != 0 {
		t.Errorf("quiescent file: unexpected NODESTATE after unmap")
	}
}

// TestFSMutationLogWriteWhileOpenDrained checks that a file written while it stays open for
// write gets an exact, up-to-date NODESTATE at every drain (live mutation channels are
// folded at the pause), and that the writes themselves produce no records: exactly one
// NODESTATE per drain.
func TestFSMutationLogWriteWhileOpenDrained(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "v0")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fd := fs.openForWrite("f")
	fs.writeTo(fd, "12345")
	first := fs.writeLog(base.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("drain while open: got %d NODESTATEs, want exactly 1", got)
	}
	if got := st.sizes[ino]; got != 5 {
		t.Errorf("drain while open: size = %d, want 5", got)
	}
	first.wantPresent("./f")

	// More writes, still no close: the next drain catches up again.
	fs.writeTo(fd, "abcdefgh") // offsets 5..12
	second := fs.writeLog(first.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("second drain while open: got %d NODESTATEs, want exactly 1", got)
	}
	if got := st.sizes[ino]; got != 13 {
		t.Errorf("second drain while open: size = %d, want 13", got)
	}

	// Closing emits one final NODESTATE during execution; later drains emit nothing.
	fs.closeFd(fd)
	third := fs.writeLog(second.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("drain at close: got %d NODESTATEs, want exactly 1", got)
	}
	third.wantPresent("./f")
	fs.writeLog(third.gen, st)
	if got := st.nodeStates[ino]; got != 0 {
		t.Errorf("after close: got %d NODESTATEs, want 0", got)
	}
}

// TestFSMutationLogCloseEmitsNodeState checks that a file written and closed within a
// generation produces exactly one content record -- at close (writes through an open
// description are journaled lazily, not per write).
func TestFSMutationLogCloseEmitsNodeState(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "v0")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fd := fs.openForWrite("f")
	fs.writeTo(fd, "12345678")
	fs.closeFd(fd)

	delta := fs.writeLog(base.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("write+close in one generation: got %d NODESTATEs, want exactly 1 (at close)", got)
	}
	if got := st.sizes[ino]; got != 8 {
		t.Errorf("close NODESTATE: size = %d, want 8", got)
	}
	delta.wantPresentOnce("./f")
}

// TestFSMutationLogOpenForWriteRefcount checks that the open-for-write set counts writable
// descriptions per inode: the file stays covered (a drain emits) until the last one closes.
func TestFSMutationLogOpenForWriteRefcount(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "x")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fd1 := fs.openForWrite("f")
	fd2 := fs.openForWrite("f")
	fs.writeTo(fd1, "11")
	d1 := fs.writeLog(base.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("two writers, one wrote: got %d NODESTATEs, want 1", got)
	}

	// Closing one of two descriptions emits nothing and keeps the file covered.
	fs.closeFd(fd1)
	d2 := fs.writeLog(d1.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("one writer left: got %d NODESTATEs, want 1 (still open)", got)
	}

	// The last close emits exactly one NODESTATE.
	fs.writeTo(fd2, "2222")
	fs.closeFd(fd2)
	d3 := fs.writeLog(d2.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("last close: got %d NODESTATEs, want exactly 1", got)
	}
	d3.wantPresent("./f")
	fs.writeLog(d3.gen, st)
	if got := st.nodeStates[ino]; got != 0 {
		t.Errorf("everything closed: got %d NODESTATEs, want 0", got)
	}
}

// TestFSMutationLogReadonlyOpenNotTracked checks that read-only opens never enter the
// open-for-write set (and so produce no drain-time NODESTATEs, and none at close either).
func TestFSMutationLogReadonlyOpenNotTracked(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "xyz")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fd := fs.openReadonly("f")
	d1 := fs.writeLog(base.gen, st)
	if got := st.nodeStates[ino]; got != 0 {
		t.Errorf("read-only open: got %d NODESTATEs, want 0", got)
	}

	fs.closeFd(fd)
	d2 := fs.writeLog(d1.gen, st)
	if got := st.nodeStates[ino]; got != 0 {
		t.Errorf("read-only close: got %d NODESTATEs, want 0", got)
	}
	d2.wantPresent("./f") // unchanged by any of this
}

// TestFSMutationLogUnlinkedButOpen checks that a file unlinked while still open for write
// keeps its state journaled to the end (NODESTATE at close), and is simply absent from the
// reconstructed tree.
func TestFSMutationLogUnlinkedButOpen(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "x")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fd := fs.openForWrite("f")
	fs.delete("f")
	fs.writeTo(fd, "more") // through the still-open description
	fs.closeFd(fd)

	delta := fs.writeLog(base.gen, st)
	delta.wantAbsent("./f")
	delta.wantNoWhiteout("./f")
	if got := st.nodeStates[ino]; got == 0 {
		t.Error("unlinked-but-open file: no NODESTATE journaled for the dropped write")
	}
	if got := st.sizes[ino]; got != 4 {
		t.Errorf("unlinked-but-open file: size = %d, want 4", got)
	}
}

// TestFSMutationLogSetStatEmitsNodeState checks that a metadata-only change with no open
// file description (chmod on a path) still journals a NODESTATE immediately.
func TestFSMutationLogSetStatEmitsNodeState(t *testing.T) {
	fs := newFSIndexTest(t)
	st := newFMLGState()

	fs.put("f", "data")
	base := fs.writeLog(0, st)
	ino := fs.inoOf("f")

	fs.chmod("f", 0o600)
	delta := fs.writeLog(base.gen, st)
	if got := st.nodeStates[ino]; got != 1 {
		t.Errorf("chmod: got %d NODESTATEs, want exactly 1", got)
	}
	delta.wantPresentOnce("./f")
}

// writeLog drains an FMLG segment for the changes since sinceGen, replays it into st, and
// returns an index result (reusing the shared assertion helpers) built from the
// reconstructed tree.
//
// It exercises the real host-file path: the mount adopted a persistent temp file at creation
// (see newFSIndexTest) and memcpy'd records into it during the harness mutations.
// The drain re-emits mmap-tracked files and writes the header; the segment is read back
// from [0, length).
func (h *fsIndexTest) writeLog(sinceGen uint64, st *fmlgState) index {
	h.t.Helper()
	gen, length, err := FSMutationLogWrite(h.ctx, h.fs, sinceGen)
	if err != nil {
		h.t.Fatalf("FSMutationLogWrite(sinceGen=%d): %v", sinceGen, err)
	}
	buf := make([]byte, length)
	if length > 0 {
		f, err := os.Open(h.logPath)
		if err != nil {
			h.t.Fatalf("open log file: %v", err)
		}
		defer f.Close()
		if _, err := f.ReadAt(buf, 0); err != nil {
			h.t.Fatalf("read log segment [0,%d): %v", length, err)
		}
	}
	st.apply(h.t, buf)
	present, whiteouts := st.flatten()
	return index{t: h.t, gen: gen, present: present, whiteouts: whiteouts}
}

// inoOf returns the inode number of the entry at path.
func (h *fsIndexTest) inoOf(path string) uint64 {
	h.t.Helper()
	tfs := h.fs.Impl().(*filesystem)
	tfs.mu.RLock()
	defer tfs.mu.RUnlock()
	return h.lookupLocked(tfs, path).inode.ino
}

// fmlgNode is a replayed node: its structural identity plus (for whiteout detection) the
// device numbers a CREATE carried.
type fmlgNode struct {
	ftype        uint8
	major, minor uint32
}

// fmlgState is the consumer-side inode tree a sequence of FMLG segments replays into. It
// mirrors what the modal-runtime consumer maintains.
type fmlgState struct {
	rootIno  uint64
	nodes    map[uint64]*fmlgNode
	children map[uint64]map[string]uint64 // parentIno -> name -> childIno

	// nodeStates counts NODESTATE records seen for each inode in the most recently
	// applied segment (reset per apply), so a test can assert on mmap re-emission.
	nodeStates map[uint64]int

	// sizes is the file size carried by the most recent NODESTATE for each inode,
	// persisted across applies, so a test can assert content recency.
	sizes map[uint64]uint64
}

func newFMLGState() *fmlgState {
	return &fmlgState{
		nodes:      map[uint64]*fmlgNode{},
		children:   map[uint64]map[string]uint64{},
		nodeStates: map[uint64]int{},
		sizes:      map[uint64]uint64{},
	}
}

func (s *fmlgState) edge(parentIno uint64) map[string]uint64 {
	m := s.children[parentIno]
	if m == nil {
		m = map[string]uint64{}
		s.children[parentIno] = m
	}
	return m
}

// apply replays one FMLG segment into s.
func (s *fmlgState) apply(t *testing.T, b []byte) {
	t.Helper()
	s.nodeStates = map[uint64]int{}
	if len(b) < 24 || string(b[:4]) != fmlgMagic {
		t.Fatalf("bad FMLG header: % x", b)
	}
	pos := 6 // past magic(4) + version(2)
	flags := binary.LittleEndian.Uint16(b[pos:])
	pos += 2
	rootIno := binary.LittleEndian.Uint64(b[pos:])
	pos += 8
	pos += 8 // generation

	if flags != 0 {
		t.Fatalf("unexpected FMLG header flags %#x (flags are reserved)", flags)
	}
	// The root is implicit in the header on every segment; seed it and record rootIno
	// unconditionally, since the first segment is now an ordinary incremental one that
	// reconstructs the tree from empty.
	s.rootIno = rootIno
	if s.nodes == nil {
		s.nodes = map[uint64]*fmlgNode{}
	}
	if s.nodes[rootIno] == nil {
		s.nodes[rootIno] = &fmlgNode{ftype: fmlgTypeDir}
	}

	u32 := func() uint32 { v := binary.LittleEndian.Uint32(b[pos:]); pos += 4; return v }
	u64 := func() uint64 { v := binary.LittleEndian.Uint64(b[pos:]); pos += 8; return v }
	str := func() string {
		n := int(u32())
		v := string(b[pos : pos+n])
		pos += n
		return v
	}

	for pos < len(b) {
		kind := b[pos]
		pos++
		switch kind {
		case fmlgKindCreate:
			ino := u64()
			parentIno := u64()
			name := str()
			ftype := b[pos]
			pos++
			n := &fmlgNode{ftype: ftype}
			switch ftype {
			case fmlgTypeSymlink:
				_ = str() // target
			case fmlgTypeDevice:
				n.major = u32()
				n.minor = u32()
			}
			s.nodes[ino] = n
			s.edge(parentIno)[name] = ino
		case fmlgKindRename:
			ino := u64()
			oldParentIno := u64()
			oldName := str()
			newParentIno := u64()
			newName := str()
			delete(s.edge(oldParentIno), oldName)
			s.edge(newParentIno)[newName] = ino
		case fmlgKindUnlink:
			_ = u64() // ino
			parentIno := u64()
			name := str()
			delete(s.edge(parentIno), name)
		case fmlgKindNodeState:
			ino := u64()
			s.nodeStates[ino]++
			pos += 4 + 4 + 4 + 8 // mode, uid, gid, mtimeSec
			s.sizes[ino] = u64() // size
			nseg := int(u32())
			pos += nseg * 24
			for nx := int(u32()); nx > 0; nx-- {
				pos += int(u32()) // key
				pos += int(u32()) // value
			}
		default:
			t.Fatalf("unknown FMLG record kind %d", kind)
		}
	}
}

// flatten walks the reconstructed tree from the root into live-entry and whiteout path
// sets (the shape the index assertions consume): regular files, directories, and symlinks
// are live; whiteout devices (major/minor 0/0) are whiteouts; other devices are skipped.
func (s *fmlgState) flatten() (present, whiteouts map[string]int) {
	present = map[string]int{}
	whiteouts = map[string]int{}
	var walk func(ino uint64, prefix string)
	walk = func(ino uint64, prefix string) {
		for name, childIno := range s.children[ino] {
			path := prefix + "/" + name
			n := s.nodes[childIno]
			if n == nil {
				continue
			}
			switch n.ftype {
			case fmlgTypeReg, fmlgTypeSymlink:
				present[path]++
			case fmlgTypeDir:
				present[path]++
				walk(childIno, path)
			case fmlgTypeDevice:
				if n.major == 0 && n.minor == 0 {
					whiteouts[path]++
				}
			}
		}
	}
	walk(s.rootIno, ".")
	return present, whiteouts
}
