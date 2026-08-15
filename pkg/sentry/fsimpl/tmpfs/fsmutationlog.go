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
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// ErrMutationLogOverflowed is the terminal error of a journaled mount: once a generation's
// buffered records exceed logBufCap, tracking is permanently disabled (logFailed) and every
// subsequent FSMutationLogWrite fails with this error. The consumer should stop draining the
// log and fall back to a full-walk snapshot.
var ErrMutationLogOverflowed = errors.New("fsmutationlog: mutation log overflowed; tracking disabled")

// logBufCap bounds the bytes of records (structural + content) journaled in one incremental
// generation. Exceeding it fails the log: since records are dropped from that point on, no
// later segment can be consistent, so the failure is terminal. It is a var so tests can
// lower it.
var logBufCap = 64 << 20

// logInitMapSize is the initial size of the log mmap; it grows on demand (see ensureLogCap).
// The backing file is sparse, so an unused mapping costs only address space.
const logInitMapSize = 4 << 20

// The following helpers commit records to the mutation log. When mutation logging is
// disabled they are no-ops, so ordinary tmpfs mounts don't pay the cost of this logging.

// logCreate records the creation (or hard-linking) of `child` as `name` under `parentDir`,
// immediately followed by child's NODESTATE (so a created file carries its metadata even if
// it is never written). Pipes and sockets are not recorded.
//
// Preconditions: filesystem.mu locked for writing.
func (fs *filesystem) logCreate(parentDir *directory, name string, child *dentry) {
	if !fs.logEnabled.Load() {
		return
	}
	ftype, ok := fmlgFtype(child.inode)
	if !ok {
		return
	}
	fs.logMu.Lock()
	defer fs.logMu.Unlock()
	if fs.logFailed {
		return
	}
	fs.logScratch = fmlgAppendCreate(fs.logScratch[:0], parentDir.inode.ino, name, child, ftype)
	fs.logScratch = fmlgAppendNodeState(fs.logScratch, child.inode)
	fs.appendStructuralLocked(fs.logScratch)
}

// logRename records the move of `renamed` from (oldParentIno, oldName) to (newParentIno,
// newName). A directory rename results in a single record.
//
// Preconditions: filesystem.mu locked for writing.
func (fs *filesystem) logRename(renamed *dentry, oldParentIno uint64, oldName string, newParentIno uint64, newName string) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	defer fs.logMu.Unlock()
	if fs.logFailed {
		return
	}
	fs.logScratch = fmlgAppendRename(fs.logScratch[:0], renamed.inode.ino, oldParentIno, oldName, newParentIno, newName)
	fs.appendStructuralLocked(fs.logScratch)
}

// logUnlink records the removal of the (parentIno, name) edge to child.
//
// Preconditions: filesystem.mu locked for writing.
func (fs *filesystem) logUnlink(child *dentry, parentIno uint64, name string) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	defer fs.logMu.Unlock()
	if fs.logFailed {
		return
	}
	fs.logScratch = fmlgAppendUnlink(fs.logScratch[:0], child.inode.ino, parentIno, name)
	fs.appendStructuralLocked(fs.logScratch)
}

// logDirty appends a NODESTATE carrying `in`'s current state for a mutation that has no
// close event to capture it: the path-based metadata ops (chmod/chown/utimes/truncate via
// SetStatAt, xattr set/remove) and their fd variants. File content changes go through
// logOpenForWrite/logCloseForWrite instead. Content records commute with structural
// records (see fsmutationlog_fmlg.go), so they are emitted immediately, like the
// structural records. It needs only the inode, so it is safe to call from the
// setstat/xattr sites, which do not hold filesystem.mu (callers hold at most inode.mu;
// the encode takes dataMu.RLock and the xattr lock, both inward of inode.mu).
func (fs *filesystem) logDirty(in *inode) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	defer fs.logMu.Unlock()
	if fs.logFailed {
		return
	}
	fs.logScratch = fmlgAppendNodeState(fs.logScratch[:0], in)
	fs.appendStructuralLocked(fs.logScratch)
}

// logOpenForWrite tracks that `in` has a writable file description. Mutations made through
// it produce no records; they are captured instead by the drain (a fresh NODESTATE for every
// open-for-write file, exact against the paused filestore) and by logCloseForWrite when its
// last description closes.
func (fs *filesystem) logOpenForWrite(in *inode) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	if fs.logOpenFiles == nil {
		fs.logOpenFiles = make(map[*inode]uint64)
	}
	fs.logOpenFiles[in]++
	fs.logMu.Unlock()
}

// logCloseForWrite drops `in`'s writable-description refcount; when the last one closes it
// appends a fresh NODESTATE capturing the file's state at close (its writes produced no
// records, so this is the only place they are journaled).
func (fs *filesystem) logCloseForWrite(in *inode) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	defer fs.logMu.Unlock()
	n := fs.logOpenFiles[in]
	if n > 1 {
		fs.logOpenFiles[in] = n - 1
		return
	}
	delete(fs.logOpenFiles, in)
	if fs.logFailed || fs.logFD < 0 || n == 0 {
		return
	}
	fs.logScratch = fmlgAppendNodeState(fs.logScratch[:0], in)
	fs.appendStructuralLocked(fs.logScratch)
}

// DO_NOT_SUBMIT: get rid of the "drain" terminology everywhere?
// logMmapWritable records that `in`'s file has a live writable shared memory mapping. Writes
// through such a mapping change the file in place without issuing a syscall that the sentry can observe, so
// logDirty never fires for them; instead `in` is re-emitted (a fresh NODESTATE) on every drain
// FSMutationLogWrite observes that the mapping is gone. See FSMutationLogWrite.
func (fs *filesystem) logMmapWritable(in *inode) {
	if !fs.logEnabled.Load() {
		return
	}
	fs.logMu.Lock()
	if fs.mmapWritable == nil {
		fs.mmapWritable = make(map[*inode]struct{})
	}
	fs.mmapWritable[in] = struct{}{}
	fs.logMu.Unlock()
}

// appendStructuralLocked memcpy's an encoded structural record into the mmap'd log at logOff,
// Exceeding the incremental cap or a mapping failure fails the log permanently.
//
// Preconditions: logMu locked; !fs.logFailed; fs.logFD >= 0.
func (fs *filesystem) appendStructuralLocked(rec []byte) {
	if fs.logOff+uint64(len(rec)) > uint64(logBufCap) {
		fs.setLogFailedLocked()
		return
	}
	if err := fs.writeLogAt(rec, fs.logOff); err != nil {
		fs.setLogFailedLocked()
		return
	}
	fs.logOff += uint64(len(rec))
}

// ensureLogCap grows the log mapping so it covers at least need bytes, remapping if
// necessary (ftruncate the sparse backing file, then mmap the larger size). A segment may
// need to grow past logBufCap: the cap bounds the structural records of one generation, not
// the trailing NODESTATE batch.
//
// Preconditions: fs.logFD >= 0; serialized by logMu (execution) or the paused drain.
func (fs *filesystem) ensureLogCap(need uint64) error {
	if need <= fs.logMapSize {
		return nil
	}
	newSize := fs.logMapSize
	if newSize == 0 {
		newSize = logInitMapSize
	}
	for newSize < need {
		newSize *= 2
	}
	if err := unix.Ftruncate(fs.logFD, int64(newSize)); err != nil {
		return err
	}
	m, err := unix.Mmap(fs.logFD, 0, int(newSize), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	if fs.logMapping != nil {
		unix.Munmap(fs.logMapping)
	}
	fs.logMapping = m
	fs.logMapSize = newSize
	return nil
}

// writeLogAt memcpys rec into the log mapping at off, growing the mapping if needed.
//
// Preconditions: fs.logFD >= 0; serialized by logMu (execution) or the paused drain.
func (fs *filesystem) writeLogAt(rec []byte, off uint64) error {
	if err := fs.ensureLogCap(off + uint64(len(rec))); err != nil {
		return err
	}
	copy(fs.logMapping[off:], rec)
	return nil
}

// logWriter appends records to the mapping at a running offset, recording the first error
// and becoming a no-op after one. Used by the drain's NODESTATE batch.
type logWriter struct {
	fs  *filesystem
	off uint64
	err error
}

func (w *logWriter) write(rec []byte) {
	if w.err != nil {
		return
	}
	if err := w.fs.writeLogAt(rec, w.off); err != nil {
		w.err = err
		return
	}
	w.off += uint64(len(rec))
}

// setLogFailedLocked fails the log: tracking stops and every subsequent drain returns
// ErrMutationLogOverflowed.
//
// Preconditions: logMu locked.
func (fs *filesystem) setLogFailedLocked() {
	fs.logFailed = true
}

// FSMutationLogWrite drains the mutation journal for the tmpfs overlay upper backing vfsfs
// into the compact FMLG format (see fsmutationlog_fmlg.go): the records (structural +
// NODESTATE content) were already memcpy'd into the mmap'd host log file during execution,
// so this only emits fresh NODESTATEs for the still-live mutation channels (files open for
// write; writable shared mappings) and writes the header, keeping the bulk of the write out
// of the snapshot pause.
//
// It returns the segment length: the caller reflinks the log file while paused and reads
// [0, length). A drain is incremental: sinceGen must match the last emitted generation, so
// the segment carries exactly the mutations the caller has not seen (a fresh mount starts at
// generation 0, sinceGen=0 drains its full history). There is no full baseline: a sinceGen
// mismatch (the caller lost its cursor) or a failed log (ErrMutationLogOverflowed) is
// unrecoverable, and the caller must stop draining and fall back to a full-walk snapshot.
// The mount must have adopted a log file at creation (EnableMutationLog); a restored mount
// has not, and yields an error.
//
// Preconditions: The Kernel must be paused and quiesced; not called concurrently.
func FSMutationLogWrite(ctx context.Context, vfsfs *vfs.Filesystem, sinceGen uint64) (newGen uint64, length uint64, err error) {
	fs, _ := vfsfs.Impl().(*filesystem)
	if fs == nil {
		return 0, 0, fmt.Errorf("non-tmpfs filesystem: %T", vfsfs.Impl())
	}

	fs.logMu.Lock()
	if fs.logFD < 0 {
		fs.logMu.Unlock()
		return 0, 0, fmt.Errorf("fsmutationlog: mount has no log file (mutation logging not enabled, or not supported after restore)")
	}
	if fs.logFailed {
		fs.logMu.Unlock()
		return 0, 0, ErrMutationLogOverflowed
	}
	if sinceGen != fs.lastEmittedLogGen {
		fs.logMu.Unlock()
		return 0, 0, fmt.Errorf("fsmutationlog: since-gen %d does not match last emitted generation %d", sinceGen, fs.lastEmittedLogGen)
	}

	currentGen := fs.logGen.Load()
	structEnd := fs.logOff
	// The next generation overwrites this segment (past the header). Nothing is written until
	// the container resumes, after the caller has reflinked [0, length).
	fs.logGen.Store(currentGen + 1)
	fs.lastEmittedLogGen = currentGen
	fs.logOff = fmlgHeaderSize
	fs.logMu.Unlock()

	length, err = fs.fmlgWriteDelta(currentGen, structEnd)
	if err != nil {
		return currentGen, 0, err
	}
	// No msync: the caller's reflink (XFS FICLONE, taken while paused) flushes the
	// mmap-dirtied pages, as it already does for the filestore. (msync is also not in the
	// sentry's seccomp allowlist.)
	return currentGen, length, nil
}

// fmlgWriteDelta finishes an incremental FMLG segment. The generation's records (structural
// + content) are already in the mapping at [fmlgHeaderSize, structEnd) from execution; the
// drain only emits a fresh NODESTATE for each tracked but still-live mutation channel, then
// writes the header at offset 0 (its generation is known only at drain):
//   - files open for write (logOpenFiles): writes through their descriptions produced no
//     records, so this captures their exact state against the paused filestore;
//   - files with a writable shared mapping (mmapWritable): writes through such a mapping
//     bypass the write path entirely; a file whose mapping is gone gets this one final
//     NODESTATE and leaves the tracking set.
//
// Returns the total segment length.
//
// Preconditions: The Kernel must be paused and quiesced; fs.logFD >= 0.
func (fs *filesystem) fmlgWriteDelta(gen, structEnd uint64) (uint64, error) {
	fs.logMu.Lock()
	tracked := make(map[*inode]struct{}, len(fs.logOpenFiles)+len(fs.mmapWritable))
	for in := range fs.logOpenFiles {
		tracked[in] = struct{}{}
	}
	for in := range fs.mmapWritable {
		tracked[in] = struct{}{}
		if rf, ok := in.impl.(*regularFile); !ok || !rf.hasWritableMapping() {
			delete(fs.mmapWritable, in)
		}
	}
	fs.logMu.Unlock()

	w := &logWriter{fs: fs, off: structEnd}
	var rec []byte
	for in := range tracked {
		rec = fmlgAppendNodeState(rec[:0], in)
		w.write(rec)
	}
	if w.err != nil {
		return 0, w.err
	}
	hdr := fmlgHeader(nil, fs.root.inode.ino, gen)
	if err := fs.writeLogAt(hdr, 0); err != nil {
		return 0, err
	}
	return w.off, nil
}
