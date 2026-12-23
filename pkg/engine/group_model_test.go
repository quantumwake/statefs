package engine

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/tier"
)

// The model: two members of a group hold the namespace "ns", whose row at
// position p has i = p. One leads and takes appends; the other gets the rows
// from its feed cursor or, below that, from its blocks, by the rules of
// node/bootstrap.go. Steps come at random: appends, seals, merges, clean
// stops, crashes, bootstraps that stop in the middle or crash inside an
// install, a delete or a cut of the follower's copy, and a change of the
// leader. After each step both members must answer their rows, each at its
// position, and hold no block with a gap in front of it, an overlap or a wrong
// row count.
//
//	STATEFS_GROUP_SEEDS=200 STATEFS_GROUP_FIRST=1000 go test ./pkg/engine -run TestGroupModel

type groupMember struct {
	*Engine
	cfg    Config
	remote string // directory that stands for the S3 tier; empty: none
}

type groupModel struct {
	t        *testing.T
	rng      *rand.Rand
	leader   *groupMember
	follower *groupMember
	head     int64 // of the leader
	steps    map[string]int
	log      []string
}

func TestGroupModel(t *testing.T) {
	seeds, first := 6, 1
	if n, err := strconv.Atoi(os.Getenv("STATEFS_GROUP_SEEDS")); err == nil {
		seeds = n
	}
	if n, err := strconv.Atoi(os.Getenv("STATEFS_GROUP_FIRST")); err == nil {
		first = n
	}

	for seed := first; seed < first+seeds; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			t.Parallel()
			m := &groupModel{t: t, rng: rand.New(rand.NewPCG(uint64(seed), 7)), steps: map[string]int{}}
			m.leader, m.follower = m.newMember(seed%3 == 0), m.newMember(seed%3 == 0)
			defer func() {
				if t.Failed() {
					t.Logf("steps before the failure: %v", m.log[max(0, len(m.log)-25):])
				}
				t.Logf("%v", m.steps)
				_ = m.leader.Close()
				_ = m.follower.Close()
			}()
			for range 120 {
				m.step()
			}
			m.bootstrap(1 << 30)
			for !m.followed() { // one follow can end early
				m.follow()
			}
			m.check(m.leader, m.head)
			m.check(m.follower, m.head)
		})
	}
}

func (m *groupModel) newMember(tiered bool) *groupMember {
	cfg := walConfig(m.t.TempDir())
	cfg.WALRetainUnacked = true
	cfg.MaxRowsPerFile = 20 + m.rng.IntN(40)
	cfg.Compaction.MinBlocksToCompact = 2
	cfg.Compaction.MaxRowsPerFile = 100 + m.rng.IntN(300)
	cfg.DiskCacheDisabled = true
	out := &groupMember{cfg: cfg}
	if tiered {
		out.remote = m.t.TempDir()
	}
	m.open(out)
	return out
}

func (m *groupModel) open(g *groupMember) {
	g.Engine = openEngine(m.t, g.cfg)
	if g.remote == "" {
		return
	}

	remote, err := tier.NewLocalStorage(g.remote)
	if err != nil {
		m.t.Fatal(err)
	}
	g.WithS3(remote)
}

func (m *groupModel) step() {
	l, f := m.leader, m.follower
	one := func() *groupMember {
		if m.rng.IntN(2) == 0 {
			return l
		}
		return f
	}

	ctx := context.Background()
	name := ""
	switch n := m.rng.IntN(100); {
	case n < 22:
		name = "append"
		rows := 1 + m.rng.IntN(45)
		if _, err := l.Append(ctx, "ns", makeRecs(int(m.head), rows)); err != nil {
			m.t.Fatal(err)
		}
		m.head += int64(rows)
	case n < 40:
		name = "follow"
		m.follow()
	case n < 52:
		name = "seal"
		if _, err := one().SealTail(ctx, "ns", false); err != nil {
			m.t.Fatal(err)
		}
	case n < 60:
		name = "compact"
		if err := one().Compact(ctx, "ns"); err != nil {
			m.t.Fatal(err)
		}
	case n < 66:
		name = "stop"
		g := one()
		if err := g.Close(); err != nil {
			m.t.Fatal(err)
		}
		m.open(g)
	case n < 72:
		name = "crash"
		g := one()
		m.kill(g)
		m.open(g)
	case n < 80:
		name = "bootstrap"
		m.bootstrap(1 << 30)
	case n < 86:
		name = "part of a bootstrap"
		m.bootstrap(1 + m.rng.IntN(2))
	case n < 92:
		name = "crash in a bootstrap"
		m.crashInBootstrap()
	case n < 94:
		name = "delete on the follower"
		if err := f.DeleteNamespace(ctx, "ns"); err != nil {
			m.t.Fatal(err)
		}
	case n < 96:
		name = "cut of the follower"
		if head, _ := f.Head(ctx, "ns"); head > 0 {
			if _, err := f.TruncateToFork(ctx, "ns", m.rng.Int64N(head), ""); err != nil {
				m.t.Fatal(err)
			}
		}
	default:
		// The directory promotes a member that has each row.
		if head, _ := f.Head(ctx, "ns"); head != m.head {
			return
		}
		name = "change of the leader"
		m.leader, m.follower = f, l
	}

	m.steps[name]++
	m.log = append(m.log, name)
	m.check(m.leader, m.head)
	m.check(m.follower, -1)
}

// kill ends the member as a crash does. The compactor and the sealer have to
// be quiet, because in this process they live on.
func (m *groupModel) kill(g *groupMember) {
	g.stopCompactor()
	g.stopSealer()
	crash(g.Engine)
}

// followed says if the follower is at the leader's head.
func (m *groupModel) followed() bool {
	head, err := m.follower.Head(context.Background(), "ns")
	if err != nil {
		m.t.Fatal(err)
	}

	return head >= m.head
}

// follow reads the leader's log from the follower's head until it is at the
// leader's head, or until the leader says that a bootstrap is necessary.
func (m *groupModel) follow() {
	for {
		head, err := m.follower.Head(context.Background(), "ns")
		if err != nil {
			m.t.Fatal(err)
		}
		if head >= m.head {
			return
		}

		rows, err := m.leader.OpenReplicaCursor("ns", head).Next(int64(1 + m.rng.IntN(60)))
		if errors.Is(err, ErrBelowWatermark) {
			m.bootstrap(1 << 30)
			if now, _ := m.follower.Head(context.Background(), "ns"); now <= head {
				m.t.Fatalf("the leader asks for a bootstrap at %d and it brings nothing", head)
			}
			continue
		}
		if err != nil {
			m.t.Fatal(err)
		}
		if len(rows) == 0 {
			continue
		}
		if _, err := m.follower.AppendAt(context.Background(), "ns", rows, head); err != nil {
			m.t.Fatal(err)
		}
		if m.rng.IntN(6) == 0 {
			return // the stream ends
		}
	}
}

// bootstrap copies at most limit blocks, with reads and a seal beside it.
func (m *groupModel) bootstrap(limit int) {
	f := m.follower.Engine
	stop := make(chan struct{})
	var beside sync.WaitGroup
	for range 2 {
		seed := m.rng.Uint64()
		beside.Go(func() {
			rng := rand.New(rand.NewPCG(seed, 1))
			for {
				select {
				case <-stop:
					return
				default:
				}
				head, _ := f.Head(context.Background(), "ns")
				at := rng.Int64N(head + 1)
				page, err := f.Read(context.Background(), "ns", at, 1+rng.Int64N(80))
				if err != nil {
					m.t.Errorf("read at %d beside a bootstrap: %v", at, err)
					return
				}
				for i, r := range page.Records {
					if r["i"] != at+int64(i) {
						m.t.Errorf("beside a bootstrap position %d gives row %v", at+int64(i), r["i"])
						return
					}
				}
			}
		})
	}
	if m.rng.IntN(3) == 0 {
		beside.Go(func() { _, _ = f.SealTail(context.Background(), "ns", false) })
	}

	m.install(limit)
	close(stop)
	beside.Wait()
	if m.t.Failed() {
		m.t.FailNow()
	}
}

func (m *groupModel) install(limit int) {
	ctx := context.Background()
	l, f := m.leader.Engine, m.follower.Engine
	blocks, err := l.SealedBlocks(ctx, "ns")
	if err != nil {
		m.t.Fatal(err)
	}
	if len(blocks) == 0 {
		return
	}
	wanted, err := f.RowsWanted(ctx, "ns", blocks[len(blocks)-1].RowEnd+1)
	if err != nil {
		m.t.Fatal(err)
	}
	if m.rng.IntN(4) == 0 { // a caller with the wrong rule: the engine must not lose a row for it
		head, _ := f.Head(ctx, "ns")
		wanted = []RowRange{{head, 1 << 40}}
	}

	for _, b := range blocks {
		if limit == 0 {
			return
		}
		if !Overlaps(wanted, b.RowStart, b.RowEnd) {
			continue
		}
		data, meta, err := l.ReadBlockFile(ctx, "ns", b.ID)
		if err != nil {
			m.t.Fatal(err)
		}
		if err := f.InstallBlock(ctx, meta, data); err != nil {
			m.t.Fatalf("install %d to %d: %v", b.RowStart, b.RowEnd, err)
		}
		limit--
	}
}

// crashInBootstrap takes a copy of the follower's files behind one random step
// of an install, and goes on with the copy.
func (m *groupModel) crashInBootstrap() {
	at := m.rng.IntN(8)
	dir := m.t.TempDir()
	taken := false
	f := m.follower
	f.installStep = func(string) {
		if at--; at != 0 || taken {
			return
		}
		taken = true
		copyMember(m.t, filepath.Dir(f.cfg.ManifestPath), dir)
	}
	m.install(1 << 30)
	f.installStep = nil
	if !taken {
		return
	}

	m.kill(f)
	f.cfg.LocalPath, f.cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	m.open(f)
}

func copyMember(t *testing.T, from, to string) {
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Errorf("copy: %v", err)
	}
}

// check reads the member. want is its head, or -1 when any head will do.
func (m *groupModel) check(g *groupMember, want int64) {
	m.t.Helper()
	head, err := g.Head(context.Background(), "ns")
	if err != nil {
		m.t.Fatal(err)
	}
	if want >= 0 && head != want || head > m.head {
		m.t.Fatalf("head %d, want %d of %d", head, want, m.head)
	}
	holdsRows(m.t, g.Engine, head)
	if faults := g.RowFaults(); faults != (RowFaultCounts{}) {
		m.t.Fatalf("the engine found faults when it opened: %+v", faults)
	}
}
