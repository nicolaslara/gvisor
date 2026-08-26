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

package kernel

import (
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
)

const testPage = uint64(hostarch.PageSize)

func TestOOMBadness(t *testing.T) {
	const limit = 1000 * testPage
	for _, tc := range []struct {
		name    string
		rss     uint64
		adj     int32
		wantMin int64 // lower bound; exact value asserted where deterministic
		want    int64 // if non-zero, assert exact
	}{
		{name: "plain", rss: 100 * testPage, adj: 0, want: 100},
		{name: "adj_positive_bias", rss: 100 * testPage, adj: 100, want: 100 + 100},
		{name: "adj_negative_bias", rss: 500 * testPage, adj: -100, want: 500 - 100},
		{name: "floor_at_one", rss: 0, adj: 0, want: 1},
		{name: "negative_clamped_to_one", rss: 10 * testPage, adj: -1000, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := oomBadness(tc.rss, tc.adj, limit)
			if tc.want != 0 && got != tc.want {
				t.Errorf("oomBadness(%d,%d,%d) = %d, want %d", tc.rss, tc.adj, limit, got, tc.want)
			}
			if got < 1 {
				t.Errorf("oomBadness returned %d, must be >= 1", got)
			}
		})
	}
}

func TestSelectOOMVictimHighestRSS(t *testing.T) {
	const limit = 1000 * testPage
	cands := []oomCandidate{
		{tgid: 1, rssBytes: 10 * testPage, oomScoreAdj: 0},
		{tgid: 2, rssBytes: 500 * testPage, oomScoreAdj: 0},
		{tgid: 3, rssBytes: 100 * testPage, oomScoreAdj: 0},
	}
	v, ok := selectOOMVictim(cands, limit)
	if !ok || v.tgid != 2 {
		t.Errorf("selectOOMVictim = (%+v, %v), want tgid 2", v, ok)
	}
}

func TestSelectOOMVictimAdjBias(t *testing.T) {
	const limit = 1000 * testPage
	// tgid 1 has less RSS but a large positive adj, which should make it the
	// victim over the larger-RSS but adj=0 process.
	cands := []oomCandidate{
		{tgid: 1, rssBytes: 100 * testPage, oomScoreAdj: 500}, // 100 + 500 = 600
		{tgid: 2, rssBytes: 400 * testPage, oomScoreAdj: 0},   // 400
	}
	v, ok := selectOOMVictim(cands, limit)
	if !ok || v.tgid != 1 {
		t.Errorf("selectOOMVictim = (%+v, %v), want tgid 1 (adj bias)", v, ok)
	}
}

func TestSelectOOMVictimImmune(t *testing.T) {
	const limit = 1000 * testPage
	// The largest process is immune (adj == oomScoreAdjMin); the next largest
	// non-immune process must be chosen.
	cands := []oomCandidate{
		{tgid: 1, rssBytes: 900 * testPage, oomScoreAdj: oomScoreAdjMin},
		{tgid: 2, rssBytes: 200 * testPage, oomScoreAdj: 0},
		{tgid: 3, rssBytes: 100 * testPage, oomScoreAdj: 0},
	}
	v, ok := selectOOMVictim(cands, limit)
	if !ok || v.tgid != 2 {
		t.Errorf("selectOOMVictim = (%+v, %v), want tgid 2 (immune skipped)", v, ok)
	}
}

func TestSelectOOMVictimAllImmune(t *testing.T) {
	const limit = 1000 * testPage
	cands := []oomCandidate{
		{tgid: 1, rssBytes: 900 * testPage, oomScoreAdj: oomScoreAdjMin},
		{tgid: 2, rssBytes: 200 * testPage, oomScoreAdj: oomScoreAdjMin},
	}
	if _, ok := selectOOMVictim(cands, limit); ok {
		t.Error("selectOOMVictim returned a victim, want none (all immune)")
	}
}

func TestSelectOOMVictimEmpty(t *testing.T) {
	if _, ok := selectOOMVictim(nil, 1000*testPage); ok {
		t.Error("selectOOMVictim(nil) returned a victim, want none")
	}
}

// fakeProc is a simulated guest process for the manager tests.
type fakeProc struct {
	tgid  int32
	rss   uint64
	adj   int32
	alive bool
}

// fakeOOMEnv is a test oomEnv where killing a process immediately frees its
// memory (simulating synchronous reclaim).
type fakeOOMEnv struct {
	mu        sync.Mutex
	procs     []*fakeProc
	limit     uint64
	watermark uint64
	kills     int
}

func (e *fakeOOMEnv) usageBytes() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	var total uint64
	for _, p := range e.procs {
		if p.alive {
			total += p.rss
		}
	}
	return total
}

func (e *fakeOOMEnv) limitBytes() uint64     { return e.limit }
func (e *fakeOOMEnv) watermarkBytes() uint64 { return e.watermark }

func (e *fakeOOMEnv) overLimitCgroups() []cgroupPressure         { return nil }
func (e *fakeOOMEnv) cgroupUsage(ids map[uint32]struct{}) uint64 { return 0 }

func (e *fakeOOMEnv) snapshot() []oomCandidate {
	e.mu.Lock()
	defer e.mu.Unlock()
	var cands []oomCandidate
	for _, p := range e.procs {
		if !p.alive {
			continue
		}
		p := p
		cands = append(cands, oomCandidate{
			tgid:        p.tgid,
			rssBytes:    p.rss,
			oomScoreAdj: p.adj,
			kill: func() error {
				e.mu.Lock()
				defer e.mu.Unlock()
				p.alive = false
				e.kills++
				return nil
			},
		})
	}
	return cands
}

func newTestManager(env oomEnv) *oomManager {
	m := newOOMManager(env)
	// Shrink timings so the test is fast; drive exclusively via kick. The fake
	// env reclaims synchronously, so between kills the manager hits the reclaim
	// timeout path; keep it short to avoid slow tests.
	m.pollInterval = time.Hour
	m.reclaimPollInterval = time.Millisecond
	m.reclaimTimeout = 20 * time.Millisecond
	return m
}

func TestHandlePressureKillsUntilUnderWatermark(t *testing.T) {
	env := &fakeOOMEnv{
		limit:     1000 * testPage,
		watermark: 800 * testPage,
		procs: []*fakeProc{
			{tgid: 1, rss: 300 * testPage, adj: 0, alive: true},
			{tgid: 2, rss: 300 * testPage, adj: 0, alive: true},
			{tgid: 3, rss: 300 * testPage, adj: 0, alive: true},
			{tgid: 4, rss: 300 * testPage, adj: 0, alive: true}, // total 1200 > wm
		},
	}
	m := newTestManager(env)
	m.handlePressure()
	if got := env.usageBytes(); got > env.watermark {
		t.Errorf("usage after handlePressure = %d, want <= watermark %d", got, env.watermark)
	}
	// Exactly two kills bring usage to 600 (<= 800); a third would be wasteful.
	if env.kills != 2 {
		t.Errorf("kills = %d, want 2", env.kills)
	}
}

func TestHandlePressureNoVictimTerminates(t *testing.T) {
	// Over watermark but every process is immune: must return promptly without
	// spinning or killing.
	env := &fakeOOMEnv{
		limit:     1000 * testPage,
		watermark: 100 * testPage,
		procs: []*fakeProc{
			{tgid: 1, rss: 500 * testPage, adj: oomScoreAdjMin, alive: true},
		},
	}
	m := newTestManager(env)
	done := make(chan struct{})
	go func() {
		m.handlePressure()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handlePressure did not terminate with no eligible victim")
	}
	if env.kills != 0 {
		t.Errorf("kills = %d, want 0", env.kills)
	}
}

func TestHandlePressureUnderWatermarkNoKill(t *testing.T) {
	env := &fakeOOMEnv{
		limit:     1000 * testPage,
		watermark: 800 * testPage,
		procs: []*fakeProc{
			{tgid: 1, rss: 100 * testPage, adj: 0, alive: true},
		},
	}
	m := newTestManager(env)
	m.handlePressure()
	if env.kills != 0 {
		t.Errorf("kills = %d, want 0 (under watermark)", env.kills)
	}
}

func TestManagerRunKickTriggersKill(t *testing.T) {
	env := &fakeOOMEnv{
		limit:     1000 * testPage,
		watermark: 500 * testPage,
		procs: []*fakeProc{
			{tgid: 1, rss: 700 * testPage, adj: 0, alive: true},
		},
	}
	m := newTestManager(env)
	go m.run()
	defer close(m.stop)

	m.kick <- struct{}{}

	deadline := time.After(5 * time.Second)
	for env.usageBytes() > env.watermark {
		select {
		case <-deadline:
			t.Fatalf("manager did not reduce usage below watermark; usage=%d", env.usageBytes())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if got := m.oomKills.Load(); got == 0 {
		t.Error("oomKills counter not incremented")
	}
}

// TestOOMKillsPerMemCg verifies per-memory-cgroup OOM kill accounting used by
// cgroupfs's memory.events.
func TestOOMKillsPerMemCg(t *testing.T) {
	k := &Kernel{}
	k.recordOOMKill(5)
	k.recordOOMKill(5)
	k.recordOOMKill(7)
	if got := k.OOMKillsForMemCgs(map[uint32]struct{}{5: {}}); got != 2 {
		t.Errorf("OOMKillsForMemCgs({5}) = %d, want 2", got)
	}
	if got := k.OOMKillsForMemCgs(map[uint32]struct{}{5: {}, 7: {}}); got != 3 {
		t.Errorf("OOMKillsForMemCgs({5,7}) = %d, want 3", got)
	}
	if got := k.OOMKillsForMemCgs(map[uint32]struct{}{9: {}}); got != 0 {
		t.Errorf("OOMKillsForMemCgs({9}) = %d, want 0", got)
	}
}
