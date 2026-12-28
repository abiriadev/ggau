//go:build darwin

package coreaudio

import (
	"fmt"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type handlePair struct {
	h   uintptr
	val int
}

type handleModel struct {
	live  stateful.Bundle[handlePair]
	stale stateful.Bundle[uintptr]
}

func cloneHandleModel(m handleModel) handleModel {
	return handleModel{live: m.live.Clone(), stale: m.stale.Clone()}
}

func equalHandleModel(a, b handleModel) bool {
	return a.live.Equal(b.live)
}

func hashHandleModel(m handleModel) uint64 {
	h := stateful.NewModelHasher()
	m.live.Hash(h, func(h *stateful.ModelHasher, p handlePair) {
		h.WriteUint64(uint64(p.h))
		h.WriteInt(p.val)
	})
	return h.Sum64()
}

func handleActions() []stateful.ActionSpec[*handleTable[int], handleModel] {
	type getRes struct {
		v  int
		ok bool
	}

	addRule := stateful.StaticRule("Add", 5, gen.IntRange(1, 1000),
		func(tab *handleTable[int], v int) uintptr {
			val := v
			return tab.add(&val)
		},
		func(m *handleModel, v int, h uintptr) error {
			if h == 0 {
				return fmt.Errorf("add returned 0 handle")
			}
			for _, cur := range m.live.Items() {
				if cur.h == h {
					return fmt.Errorf("duplicate live handle %#x", h)
				}
			}
			m.live.Add(handlePair{h: h, val: v})
			return nil
		},
	)

	getLive := stateful.BundleRule("GetLive", 5,
		func(m handleModel) stateful.Bundle[handlePair] { return m.live },
		nil,
		func(tab *handleTable[int], p handlePair, _ struct{}) getRes {
			if got := tab.get(p.h); got != nil {
				return getRes{*got, true}
			}
			return getRes{}
		},
		func(m *handleModel, p handlePair, _ struct{}, res getRes) error {
			// Total under RunParallel: handle concurrent Remove gracefully.
			stillLive := m.live.Contains(p)
			if stillLive {
				if !res.ok || res.v != p.val {
					return fmt.Errorf("live %#x: got (%d,%v), want (%d,true)", p.h, res.v, res.ok, p.val)
				}
			} else if res.ok {
				return fmt.Errorf("removed %#x: got %d, want nil", p.h, res.v)
			}
			return nil
		},
		stateful.BundleRuleOpts[handleModel, handlePair, struct{}]{},
	)

	removeLive := stateful.BundleRule("Remove", 4,
		func(m handleModel) stateful.Bundle[handlePair] { return m.live },
		nil,
		func(tab *handleTable[int], p handlePair, _ struct{}) struct{} {
			tab.remove(p.h)
			return struct{}{}
		},
		func(m *handleModel, p handlePair, _ struct{}, _ struct{}) error {
			m.live.Remove(p)
			m.stale.Add(p.h)
			return nil
		},
		stateful.BundleRuleOpts[handleModel, handlePair, struct{}]{},
	)

	getStale := stateful.BundleRule("GetStale", 4,
		func(m handleModel) stateful.Bundle[uintptr] { return m.stale },
		nil,
		func(tab *handleTable[int], h uintptr, _ struct{}) getRes {
			if got := tab.get(h); got != nil {
				return getRes{*got, true}
			}
			return getRes{}
		},
		func(m *handleModel, h uintptr, _ struct{}, res getRes) error {
			for _, cur := range m.live.Items() {
				if cur.h == h {
					return nil
				}
			}
			if res.ok {
				return fmt.Errorf("stale handle %#x returned %d", h, res.v)
			}
			return nil
		},
		stateful.BundleRuleOpts[handleModel, uintptr, struct{}]{},
	)

	getBogus := stateful.StaticRule("GetBogus", 3, gen.OneOf[uintptr](0, 1, 2, 1<<handleIndexBits|1, 2<<handleIndexBits|1, 3<<handleIndexBits|1),
		func(tab *handleTable[int], h uintptr) getRes {
			if got := tab.get(h); got != nil {
				return getRes{*got, true}
			}
			return getRes{}
		},
		func(m *handleModel, h uintptr, res getRes) error {
			for _, cur := range m.live.Items() {
				if cur.h == h {
					if !res.ok || res.v != cur.val {
						return fmt.Errorf("live %#x returned (%d,%v), want %d", h, res.v, res.ok, cur.val)
					}
					return nil
				}
			}
			if res.ok {
				return fmt.Errorf("bogus handle %#x returned %d", h, res.v)
			}
			return nil
		},
	)

	removeBogus := stateful.StaticRule("RemoveBogus", 2, gen.OneOf[uintptr](0, 1, 2, 2<<handleIndexBits|1, 4<<handleIndexBits|1),
		func(tab *handleTable[int], h uintptr) struct{} {
			tab.remove(h)
			return struct{}{}
		},
		func(m *handleModel, h uintptr, _ struct{}) error {
			for _, cur := range m.live.Items() {
				if cur.h == h {
					m.live.Remove(cur)
					m.stale.Add(h)
					return nil
				}
			}
			return nil
		},
	)

	return []stateful.ActionSpec[*handleTable[int], handleModel]{addRule, getLive, removeLive, getStale, getBogus, removeBogus}
}

func TestHomunHandleTableStateful(t *testing.T) {
	stateful.Run(t, stateful.Config[*handleTable[int], handleModel]{
		NewSUT:    func() *handleTable[int] { return &handleTable[int]{} },
		NewModel:  func() handleModel { return handleModel{} },
		Actions:   handleActions(),
		HashModel: hashHandleModel,
		MaxSteps:  80,
		CheckInvariant: func(tab *handleTable[int], m handleModel) error {
			if tab.len() != m.live.Len() {
				return fmt.Errorf("len=%d, want %d", tab.len(), m.live.Len())
			}
			return nil
		},
	}, homun.WithChecks(150))
}

func TestHomunHandleTableParallel(t *testing.T) {
	stateful.RunParallel(t, stateful.ParallelConfig[*handleTable[int], handleModel]{
		Config: stateful.Config[*handleTable[int], handleModel]{
			NewSUT:   func() *handleTable[int] { return &handleTable[int]{} },
			NewModel: func() handleModel { return handleModel{} },
			Actions:  handleActions(),
		},
		Workers:          3,
		MaxPrefixSteps:   8,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		CloneModel:       cloneHandleModel,
		EqualModel:       equalHandleModel,
		HashModel:        hashHandleModel,
		FinalSnapshot: func(tab *handleTable[int]) func(handleModel) error {
			n := tab.len()
			return func(finalM handleModel) error {
				if n != finalM.live.Len() {
					return fmt.Errorf("final len=%d, want %d", n, finalM.live.Len())
				}
				return nil
			}
		},
	}, homun.WithChecks(60))
}
