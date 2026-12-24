// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"cmp"
	"container/heap"
	"slices"

	"cmd/compile/internal/ir"
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/block"
	"cmd/compile/internal/ssa/ssabase"
	"cmd/compile/internal/ssa/ssaop"
)

// The spill pair pass helps the backend to use paired loads and stores
// (LDP and STP on arm64) for the spills and restores made by regalloc.
//
// Two restores (or two spills) can use one paired instruction if they are
// next to each other in the instruction stream and their stack slots are next
// to each other in the frame. When this pass runs neither is decided for good:
// spills and restores can still move within their block, and stack slots get
// their frame offsets only in ssagen.AllocFrame. So the pass does the
// following.
//
//  1. For each spill and restore, find how far it can move up and down in
//     its block. Two of them that can meet are a candidate pair, and vote for
//     having their slots adjacent.
//  2. Choose which slots will be adjacent, greedily by the weight of the
//     votes. A slot has at most two neighbors, so the result is a set of
//     chains of slots. They are passed to AllocFrame in f.SpillSlotChains.
//  3. Move the spills and restores of adjacent slots together.
//
// The Prog-level pass in cmd/compile/internal/arm64/pair.go then does the
// actual pairing. Nothing depends on it: if it can't pair two instructions,
// e.g. because of their final offsets, they stay as they are.
//
// Moving spills and restores needs no alias analysis. Spill slots
// don't have their address taken, so only instructions that name the slot can
// access it. They never move over calls, so what is live at a call does not
// change.

const (
	// spillPairWindow is how many values a spill or restore can move over.
	spillPairWindow = 64
	// spillPairPartners is how many preceding spills or restores we consider
	// as partners for each one.
	spillPairPartners = 16
)

// spillKind says which spills and restores can be paired with each other.
// Zero means that there is no paired instruction.
type spillKind uint8

const (
	spillKindNone  spillKind = iota
	spillKindInt64           // any 8-byte value in an integer register
	spillKindInt32           // sign-extending when loaded
	spillKindUint32
	spillKindFloat64
	spillKindFloat32
	spillKindVec128

	spillKindStore spillKind = 1 << 7
)

// spillOp is a spill or restore that might be paired.
type spillOp struct {
	v         *ssa.Value
	slot      int32 // index in spillPairState.slots
	kind      spillKind
	reg       ssaop.Register // register loaded or stored
	idx       int32          // initial index in v.Block.Values
	up, down  int32          // can move to any index from up to down
	mate      int32          // index of the matched op, or -1
	firstPair int32          // head of the list of candidate pairs, or -1
}

// spillSlot is a stack slot used by at least one spillOp.
type spillSlot struct {
	n     *ir.Name
	off   int64 // offset in n
	size  int64
	fixed bool     // the place in the frame is already decided
	param bool     // in the parameter area; n.FrameOffset is valid
	adj   [2]int32 // neighbors in the chain, or -1
	link  int32    // union-find parent, for chains
	addr  int64    // address within the chain or within the fixed area
	chain int32    // which chain or fixed area
}

// spillPairing is a candidate pair of spillOps, x before y.
type spillPairing struct {
	x, y         int32 // indexes of ops
	edge         int32
	w            int32
	dead         bool
	nextInEdge   int32
	nextX, nextY int32 // next candidate pair with the same x (y)
}

// spillEdge collects all candidate pairings for a pair of slots.
type spillEdge struct {
	a, b        int32 // indexes of slots
	w           int64 // sum of the weights of pairings that are not dead
	first, last int32 // list of pairings
}

// spillEffects summarizes what a value does with registers and stack slots.
type spillEffects struct {
	reads, writes ssaop.RegMask
	n             *ir.Name // stack variable accessed, if any
	off, size     int64    // which part of n; everything if size is 0
	writesSlot    bool
	barrier       bool // nothing can move over it
	glued         bool // forms a pair with the next value
}

func (a *spillEffects) conflicts(b *spillEffects) bool {
	if a.barrier || b.barrier {
		return true
	}
	if !a.writes.Intersect(b.reads.Union(b.writes)).Empty() || !a.reads.Intersect(b.writes).Empty() {
		return true
	}
	if a.n != nil && a.n == b.n && (a.writesSlot || b.writesSlot) {
		return a.size == 0 || b.size == 0 || a.off < b.off+b.size && b.off < a.off+a.size
	}
	return false
}

// spillChain is a sequence of slots that will be next to each other.
type spillChain struct {
	names []*ir.Name // empty for fixed slots
	w     int64      // sum of the weights of matched ops
}

type slotKey struct {
	n   *ir.Name
	off int64
}

type spillPairState struct {
	f       *ssa.Func
	ops     []spillOp
	slots   []spillSlot
	slotIdx map[slotKey]int32
	pairs   []spillPairing
	edges   []spillEdge
	edgeIdx map[[2]int32]int32
	effects []spillEffects // for the values of the current block
	queue   spillEdgeHeap
	chains  []spillChain
}

func spillPair(f *ssa.Func) {
	if f.Config.Arch != "arm64" {
		return
	}
	s := &spillPairState{f: f}
	// blockOps[i] is the end of the ops of f.Blocks[i] in s.ops.
	blockOps := make([]int32, len(f.Blocks))
	for i, b := range f.Blocks {
		s.findCandidates(b)
		blockOps[i] = int32(len(s.ops))
	}
	if len(s.pairs) == 0 {
		return
	}
	s.chooseChains()
	s.match()
	start := int32(0)
	for i, b := range f.Blocks {
		s.schedule(b, s.ops[start:blockOps[i]])
		start = blockOps[i]
	}
}

// spillKindOf returns the kind of v, which must be a LoadReg or StoreReg.
func spillKindOf(v *ssa.Value) spillKind {
	t := v.Type
	k := spillKindNone
	switch {
	case t.IsSIMD():
		if t.Size() == 16 {
			k = spillKindVec128
		}
	case t.IsFloat():
		switch t.Size() {
		case 4:
			k = spillKindFloat32
		case 8:
			k = spillKindFloat64
		}
	default:
		switch t.Size() {
		case 4:
			k = spillKindUint32
			if t.IsSigned() && v.Op == ssaop.OpLoadReg {
				k = spillKindInt32
			}
		case 8:
			k = spillKindInt64
		}
	}
	if k != spillKindNone && v.Op == ssaop.OpStoreReg {
		k |= spillKindStore
	}
	return k
}

// newOp returns the spillOp for v, if v is a spill or restore that can be paired.
func (s *spillPairState) newOp(v *ssa.Value, idx int) (spillOp, bool) {
	var slotVal, regVal *ssa.Value
	switch v.Op {
	case ssaop.OpLoadReg:
		slotVal, regVal = v.Args[0], v
	case ssaop.OpStoreReg:
		slotVal, regVal = v, v.Args[0]
	default:
		return spillOp{}, false
	}
	kind := spillKindOf(v)
	if kind == spillKindNone {
		return spillOp{}, false
	}
	reg, ok := s.f.GetHome(regVal.ID).(*ssabase.Register)
	if !ok {
		return spillOp{}, false
	}
	n, off := ssa.AutoVar(slotVal)
	key := slotKey{n, off}
	slot, ok := s.slotIdx[key]
	if !ok {
		slot = int32(len(s.slots))
		if s.slotIdx == nil {
			s.slotIdx = make(map[slotKey]int32)
		}
		s.slotIdx[key] = slot
		size := v.Type.Size()
		param := n.Class == ir.PPARAM || n.Class == ir.PPARAMOUT && !n.IsOutputParamInRegisters()
		s.slots = append(s.slots, spillSlot{
			n:     n,
			off:   off,
			size:  size,
			param: param,
			fixed: param || n.Type().Size() != size || size%n.Type().Alignment() != 0 || n.Addrtaken() || n.OpenDeferSlot(),
			adj:   [2]int32{-1, -1},
			link:  slot,
		})
	}
	return spillOp{v: v, slot: slot, kind: kind, reg: ssaop.Register(reg.Num), idx: int32(idx), mate: -1, firstPair: -1}, true
}

// computeEffects sets s.effects for the values of b.
func (s *spillPairState) computeEffects(b *ssa.Block) {
	s.effects = slices.Grow(s.effects[:0], len(b.Values))[:len(b.Values)]
	for i, v := range b.Values {
		s.effects[i] = s.effectsOf(v)
	}
}

func (s *spillPairState) effectsOf(v *ssa.Value) (e spillEffects) {
	switch v.Op {
	case ssaop.OpPhi, ssaop.OpArgIntReg, ssaop.OpArgFloatReg:
		// These must stay at the start of the block.
		return spillEffects{barrier: true}
	}
	if v.Op.IsCall() || v.Op.IsLoweredGetClosurePtr() {
		return spillEffects{barrier: true}
	}
	addReg := func(m *ssaop.RegMask, l ssa.Location) {
		if r, ok := l.(*ssabase.Register); ok && r != nil {
			*m = m.AddReg(ssaop.Register(r.Num))
		}
	}
	for _, a := range v.Args {
		switch l := s.f.GetHome(a.ID).(type) {
		case *ssabase.Register:
			addReg(&e.reads, l)
		case ssa.LocalSlot:
			if v.Op != ssaop.OpLoadReg {
				// Unusual use of a spilled value, like KeepAlive.
				return spillEffects{barrier: true}
			}
			e.n, e.off, e.size = l.N, l.Off, a.Type.Size()
		}
	}
	switch l := s.f.GetHome(v.ID).(type) {
	case *ssabase.Register:
		addReg(&e.writes, l)
	case ssa.LocPair:
		addReg(&e.writes, l[0])
		addReg(&e.writes, l[1])
	case ssa.LocResults:
		for _, r := range l {
			addReg(&e.writes, r)
		}
	case ssa.LocalSlot:
		e.n, e.off, e.size, e.writesSlot = l.N, l.Off, v.Type.Size(), true
	}
	if r := s.f.TempRegs[v.ID]; r != nil {
		addReg(&e.writes, r)
	}
	info := &ssaop.OpcodeTable[v.Op].Reg
	e.writes = e.writes.Union(info.Clobbers)
	if info.ClobbersArg0 {
		addReg(&e.writes, s.f.GetHome(v.Args[0].ID))
	}
	if info.ClobbersArg1 {
		addReg(&e.writes, s.f.GetHome(v.Args[1].ID))
	}
	if n, ok := v.Aux.(*ir.Name); ok && e.n == nil {
		// Some other access to a variable. This is not expected for
		// variables used as spill slots, but easy to handle.
		e.n, e.writesSlot = n, true
	}
	return e
}

// moveUp returns the lowest index that the value at index i can move to.
func (s *spillPairState) moveUp(i int) int {
	e := &s.effects[i]
	k := i
	for k > 0 && i-k < spillPairWindow && !e.conflicts(&s.effects[k-1]) {
		k--
	}
	return k
}

// moveDown returns the highest index that the value at index i can move to.
func (s *spillPairState) moveDown(i int) int {
	e := &s.effects[i]
	k := i
	for k < len(s.effects)-1 && k-i < spillPairWindow && !e.conflicts(&s.effects[k+1]) {
		k++
	}
	return k
}

// findCandidates adds the ops of b and their candidate pairs to s.
// If there are no such pairs it adds nothing.
func (s *spillPairState) findCandidates(b *ssa.Block) {
	start, npairs := len(s.ops), len(s.pairs)
	for i, v := range b.Values {
		if op, ok := s.newOp(v, i); ok {
			s.ops = append(s.ops, op)
		}
	}
	if len(s.ops)-start < 2 {
		s.ops = s.ops[:start]
		return
	}
	s.computeEffects(b)
	w := s.weight(b)
	for y := start; y < len(s.ops); y++ {
		oy := &s.ops[y]
		oy.up = int32(s.moveUp(int(oy.idx)))
		oy.down = int32(s.moveDown(int(oy.idx)))
		partners := 0
		for x := y - 1; x >= start && partners < spillPairPartners; x-- {
			ox := &s.ops[x]
			if ox.kind != oy.kind {
				continue
			}
			partners++
			if ox.reg == oy.reg || ox.slot == oy.slot || ox.down < oy.up-1 {
				continue
			}
			s.addPair(int32(x), int32(y), w)
		}
	}
	if len(s.pairs) == npairs {
		s.ops = s.ops[:start]
	}
}

// weight estimates how often b runs.
func (s *spillPairState) weight(b *ssa.Block) int32 {
	w := int32(8)
	if l := s.f.Loopnest().B2L[b.ID]; l != nil {
		w <<= 3 * min(l.Depth, 4)
	}
	if b.Kind == block.BlockExit {
		return 1
	}
	if len(b.Preds) == 1 {
		p := b.Preds[0].B
		if p.Likely == ssa.BranchLikely && p.Succs[0].B != b || p.Likely == ssa.BranchUnlikely && p.Succs[0].B == b {
			w /= 8
		}
	}
	return w
}

// canBeAdjacent reports whether AllocFrame can put a and b next to each other
// (or, for fixed slots, whether they already are).
func canBeAdjacent(a, b *spillSlot) bool {
	if a.size != b.size {
		return false
	}
	if a.fixed || b.fixed {
		var d int64
		switch {
		case a.n == b.n:
			d = a.off - b.off
		case a.param && b.param:
			d = a.n.FrameOffset() + a.off - b.n.FrameOffset() - b.off
		default:
			return false
		}
		return d == a.size || d == -a.size
	}
	return a.n.Type().Alignment() == b.n.Type().Alignment() && !a.n.Needzero() && !b.n.Needzero()
}

func (s *spillPairState) addPair(x, y, w int32) {
	ox, oy := &s.ops[x], &s.ops[y]
	a, b := min(ox.slot, oy.slot), max(ox.slot, oy.slot)
	key := [2]int32{a, b}
	e, ok := s.edgeIdx[key]
	if !ok {
		e = -1
		if canBeAdjacent(&s.slots[a], &s.slots[b]) {
			e = int32(len(s.edges))
			s.edges = append(s.edges, spillEdge{a: a, b: b, first: -1, last: -1})
		}
		if s.edgeIdx == nil {
			s.edgeIdx = make(map[[2]int32]int32)
		}
		s.edgeIdx[key] = e
	}
	if e < 0 {
		return
	}
	p := int32(len(s.pairs))
	s.pairs = append(s.pairs, spillPairing{x: x, y: y, edge: e, w: w, nextInEdge: -1, nextX: ox.firstPair, nextY: oy.firstPair})
	ox.firstPair, oy.firstPair = p, p
	ed := &s.edges[e]
	ed.w += int64(w)
	if ed.first < 0 {
		ed.first = p
	} else {
		s.pairs[ed.last].nextInEdge = p
	}
	ed.last = p
}

// chain returns the representative of the chain that slot i is in.
func (s *spillPairState) chain(i int32) int32 {
	for s.slots[i].link != i {
		s.slots[i].link = s.slots[s.slots[i].link].link
		i = s.slots[i].link
	}
	return i
}

type spillEdgeHeapEntry struct {
	w    int64
	edge int32
}

type spillEdgeHeap []spillEdgeHeapEntry

func (h spillEdgeHeap) Len() int { return len(h) }
func (h spillEdgeHeap) Less(i, j int) bool {
	return h[i].w > h[j].w || h[i].w == h[j].w && h[i].edge < h[j].edge
}
func (h spillEdgeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *spillEdgeHeap) Push(x any)   { *h = append(*h, x.(spillEdgeHeapEntry)) }
func (h *spillEdgeHeap) Pop() any {
	x := (*h)[len(*h)-1]
	*h = (*h)[:len(*h)-1]
	return x
}

// chooseChains decides which slots will be adjacent. It sets s.chains, and the
// addr and chain fields of all slots.
func (s *spillPairState) chooseChains() {
	for i := range s.edges {
		if e := &s.edges[i]; !s.slots[e.a].fixed && !s.slots[e.b].fixed {
			s.queue = append(s.queue, spillEdgeHeapEntry{e.w, int32(i)})
		}
	}
	heap.Init(&s.queue)
	for len(s.queue) > 0 {
		top := heap.Pop(&s.queue).(spillEdgeHeapEntry)
		e := &s.edges[top.edge]
		if e.w != top.w {
			// Some ops of this edge got a better partner meanwhile.
			if e.w > 0 {
				heap.Push(&s.queue, spillEdgeHeapEntry{e.w, top.edge})
			}
			continue
		}
		a, b := &s.slots[e.a], &s.slots[e.b]
		ca, cb := s.chain(e.a), s.chain(e.b)
		if a.adj[1] >= 0 || b.adj[1] >= 0 || ca == cb {
			continue
		}
		link := func(x *spillSlot, y int32) {
			if x.adj[0] < 0 {
				x.adj[0] = y
			} else {
				x.adj[1] = y
			}
		}
		link(a, e.b)
		link(b, e.a)
		s.slots[cb].link = ca
		// The ops that use this edge don't need any other.
		for p := e.first; p >= 0; p = s.pairs[p].nextInEdge {
			pr := &s.pairs[p]
			if s.ops[pr.x].mate >= 0 || s.ops[pr.y].mate >= 0 {
				continue
			}
			s.ops[pr.x].mate, s.ops[pr.y].mate = pr.y, pr.x
			s.dropPairs(pr.x)
			s.dropPairs(pr.y)
		}
	}

	// Walk each chain from one of its ends.
	s.chains = make([]spillChain, 1) // the first one is for the parameter area
	fixedChain := map[*ir.Name]int32{}
	for i := range s.slots {
		sl := &s.slots[i]
		switch {
		case sl.param:
			sl.chain, sl.addr = 0, sl.n.FrameOffset()+sl.off
		case sl.fixed:
			c, ok := fixedChain[sl.n]
			if !ok {
				c = int32(len(s.chains))
				s.chains = append(s.chains, spillChain{})
				fixedChain[sl.n] = c
			}
			sl.chain, sl.addr = c, sl.off
		case sl.chain != 0 || sl.adj[1] >= 0:
			// Already done, or not an end.
		default:
			var names []*ir.Name
			addr := int64(0)
			for prev, cur := int32(-1), int32(i); cur >= 0; {
				c := &s.slots[cur]
				c.chain, c.addr = int32(len(s.chains)), addr
				addr += c.size
				names = append(names, c.n)
				next := c.adj[0]
				if next == prev {
					next = c.adj[1]
				}
				prev, cur = cur, next
			}
			s.chains = append(s.chains, spillChain{names: names})
		}
	}
}

// dropPairs removes the weight of all candidate pairs of op o from their edges.
func (s *spillPairState) dropPairs(o int32) {
	for p := s.ops[o].firstPair; p >= 0; {
		pr := &s.pairs[p]
		if !pr.dead {
			pr.dead = true
			s.edges[pr.edge].w -= int64(pr.w)
		}
		if pr.x == o {
			p = pr.nextX
		} else {
			p = pr.nextY
		}
	}
}

// match decides which ops to pair, given the final addresses of the slots.
// Going through the pairs of adjacent slots in address order gives the most
// pairs, e.g. for restores from 4 consecutive slots it makes sure
// that we don't use the middle two and leave out the others.
// It also sets f.SpillSlotChains, since it knows the final weights.
func (s *spillPairState) match() {
	for i := range s.ops {
		s.ops[i].mate = -1
	}
	low := func(e *spillEdge) *spillSlot {
		a, b := &s.slots[e.a], &s.slots[e.b]
		if a.addr < b.addr {
			return a
		}
		return b
	}
	adjacent := s.edges[:0:0]
	for _, e := range s.edges {
		a, b := &s.slots[e.a], &s.slots[e.b]
		if d := a.addr - b.addr; a.chain == b.chain && (d == a.size || d == -a.size) {
			adjacent = append(adjacent, e)
		}
	}
	slices.SortStableFunc(adjacent, func(x, y spillEdge) int {
		a, b := low(&x), low(&y)
		return cmp.Or(cmp.Compare(a.chain, b.chain), cmp.Compare(a.addr, b.addr))
	})
	for _, e := range adjacent {
		for p := e.first; p >= 0; p = s.pairs[p].nextInEdge {
			x, y := &s.ops[s.pairs[p].x], &s.ops[s.pairs[p].y]
			if x.mate < 0 && y.mate < 0 {
				x.mate, y.mate = s.pairs[p].y, s.pairs[p].x
				s.chains[s.slots[e.a].chain].w += int64(s.pairs[p].w)
			}
		}
	}

	slices.SortStableFunc(s.chains, func(x, y spillChain) int {
		return cmp.Compare(y.w, x.w)
	})
	for _, c := range s.chains {
		if len(c.names) > 1 {
			s.f.SpillSlotChains = append(s.f.SpillSlotChains, c.names)
		}
	}
}

// schedule moves matched ops of b together. ops are all the ops of b.
func (s *spillPairState) schedule(b *ssa.Block, ops []spillOp) {
	n := 0
	for i := range ops {
		if ops[i].mate >= 0 {
			n++
		}
	}
	if n == 0 {
		return
	}
	s.computeEffects(b)
	for i := range ops {
		y := &ops[i]
		if y.mate < 0 {
			continue
		}
		x := &s.ops[y.mate]
		if x.idx >= y.idx {
			continue // handle each pair once, at its second op
		}
		// Other moves may have changed the positions, though not by much.
		xi, yi := s.index(b, x), s.index(b, y)
		if xi > yi {
			xi, yi = yi, xi
		}
		// We want x at index m and y at index m+1.
		lo := max(xi, s.moveUp(yi)-1)
		hi := min(yi-1, s.moveDown(xi))
		m := lo
		if y.kind&spillKindStore == 0 {
			// Restore early. The register is free anyway.
			for m <= hi && s.effects[m].glued {
				m++
			}
		} else {
			// Spill late, usually right after computing the second value.
			for m = hi; m >= lo && s.effects[m].glued; {
				m--
			}
		}
		if m < lo || m > hi {
			continue
		}
		s.move(b, xi, m)
		s.move(b, yi, m+1)
		s.effects[m].glued = true
	}
}

// index returns the current index of op in b.
func (s *spillPairState) index(b *ssa.Block, op *spillOp) int {
	i := int(op.idx)
	for d := 0; ; d++ {
		if i-d >= 0 && i-d < len(b.Values) && b.Values[i-d] == op.v {
			return i - d
		}
		if i+d < len(b.Values) && b.Values[i+d] == op.v {
			return i + d
		}
		if i-d < 0 && i+d >= len(b.Values) {
			op.v.Fatalf("%s not found in %s", op.v, b)
		}
	}
}

// move moves the value at index from to index to.
func (s *spillPairState) move(b *ssa.Block, from, to int) {
	v, e := b.Values[from], s.effects[from]
	if from < to {
		copy(b.Values[from:to], b.Values[from+1:to+1])
		copy(s.effects[from:to], s.effects[from+1:to+1])
	} else {
		copy(b.Values[to+1:from+1], b.Values[to:from])
		copy(s.effects[to+1:from+1], s.effects[to:from])
	}
	b.Values[to], s.effects[to] = v, e
}
