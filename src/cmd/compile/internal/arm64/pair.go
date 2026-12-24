// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package arm64

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/objw"
	"cmd/internal/obj"
	"cmd/internal/obj/arm64"
	"cmd/internal/src"
	"internal/abi"
)

// stackAccess describes a plain load or store of one register at an
// immediate offset from a base register, like "MOVD reg, off(base)" or
// "FMOVS off(base), reg". base, off, name, and sym record the memory operand's
// base register, offset, addressing class (NAME_AUTO or NAME_PARAM), and
// symbol; reg is the register stored or loaded, and size how many bytes.
type stackAccess struct {
	base, reg int16
	off       int64
	name      obj.AddrName
	sym       *obj.LSym
	size      int64
	pairAs    obj.As // instruction that does two such accesses
	isLoad    bool
}

// decodeStackAccess decodes p into a stackAccess. ok reports whether p is a
// plain load or store using an immediate-offset addressing form
// suitable for LDP/STP coalescing.
func decodeStackAccess(p *obj.Prog) (s stackAccess, ok bool) {
	var load, store obj.As
	loReg, hiReg := int16(arm64.REG_R0), int16(arm64.REG_R31)
	switch p.As {
	case arm64.AMOVD:
		s.size, load, store = 8, arm64.ALDP, arm64.ASTP
	case arm64.AMOVW:
		s.size, load, store = 4, arm64.ALDPSW, arm64.ASTPW
	case arm64.AMOVWU:
		s.size, load, store = 4, arm64.ALDPW, arm64.ASTPW
	case arm64.AFMOVS:
		s.size, load, store = 4, arm64.AFLDPS, arm64.AFSTPS
		loReg, hiReg = arm64.REG_F0, arm64.REG_F31
	case arm64.AFMOVD:
		s.size, load, store = 8, arm64.AFLDPD, arm64.AFSTPD
		loReg, hiReg = arm64.REG_F0, arm64.REG_F31
	case arm64.AFMOVQ:
		s.size, load, store = 16, arm64.AFLDPQ, arm64.AFSTPQ
		loReg, hiReg = arm64.REG_F0, arm64.REG_F31
	default:
		return stackAccess{}, false
	}
	if p.Scond != 0 || p.Reg != 0 {
		return stackAccess{}, false
	}
	var a *obj.Addr
	switch {
	case p.From.Type == obj.TYPE_MEM && p.To.Type == obj.TYPE_REG:
		a = &p.From
		s.reg = p.To.Reg
		s.isLoad = true
		s.pairAs = load
	case p.From.Type == obj.TYPE_REG && p.To.Type == obj.TYPE_MEM:
		a = &p.To
		s.reg = p.From.Reg
		s.pairAs = store
	default:
		return stackAccess{}, false
	}
	if a.Index != 0 || (a.Name != obj.NAME_AUTO && a.Name != obj.NAME_PARAM) {
		return stackAccess{}, false
	}
	if s.reg < loReg || s.reg > hiReg {
		return stackAccess{}, false
	}
	s.base, s.off, s.name, s.sym = a.Reg, a.Offset, a.Name, a.Sym
	if s.base == obj.REG_NONE {
		// Both mean the frame. The spills that defframe inserts have no register.
		s.base = arm64.REGSP
	}
	return s, true
}

// nextInst returns the first Prog after p that is an instruction, skipping
// those that don't matter for pairing.
func nextInst(p *obj.Prog) *obj.Prog {
	for q := p.Link; q != nil; q = q.Link {
		switch {
		case q.As == obj.ANOP || q.As == obj.AFUNCDATA:
		case q.As == obj.APCDATA && q.From.Offset == abi.PCDATA_ArgLiveIndex:
			// Says which arguments have been spilled, for tracebacks. These
			// don't happen between the spills.
		default:
			return q
		}
	}
	return nil
}

// ssaGenFinish runs after genssa has emitted all of a function's Progs,
// resolved its branch and jump-table targets, and finalized the frame size
// in defframe.
func ssaGenFinish(pp *objw.Progs) {
	if base.Flag.N != 0 {
		// Keep unoptimized builds unoptimized.
		return
	}
	pairSpills(pp.Text, pp.Text.To.Offset, pp.CurFunc.LSym.Func().JumpTables)
}

// pairSpills fuses adjacent pairs of loads or stores that target the same base
// register at consecutive offsets into a single LDP or STP (or one of their
// variants for other sizes and for floating point registers).
// text is the function's first Prog, framesize its final frame size, and
// jumpTables its resolved jump tables.
//
// This recovers spill/reload pairings that the SSA-level pair pass
// (cmd/compile/internal/ssa/pair.go) cannot perform: that pass runs before
// regalloc and only sees source-level loads/stores, so the STR/LDR pairs that
// regalloc later inserts for OpStoreReg/OpLoadReg never get a chance to be
// paired. The "spill pair" pass, after regalloc, moves them next to each other,
// in the code and on the stack. Doing the fusion here, as the last step of
// code generation, keeps the optimization in the compiler so the assembler can
// stay a simple translator.
func pairSpills(text *obj.Prog, framesize int64, jumpTables []obj.JumpTable) {
	// Branch and jump-table targets, collected lazily once a candidate pair
	// survives the cheaper checks; most functions have no candidates.
	// Fusing into the first of a pair whose second instruction is a target
	// would silently change control flow: paths that jump directly to the
	// second instruction would skip the work the LDP/STP now does at the
	// first instruction's position.
	var isTarget map[*obj.Prog]bool
	targetBetween := func(p, q *obj.Prog) bool { // in (p, q]
		if isTarget == nil {
			isTarget = map[*obj.Prog]bool{}
			for p := text; p != nil; p = p.Link {
				if t := p.To.Target(); t != nil {
					isTarget[t] = true
				}
			}
			for _, jt := range jumpTables {
				for _, t := range jt.Targets {
					isTarget[t] = true
				}
			}
		}
		for p != q {
			p = p.Link
			if isTarget[p] {
				return true
			}
		}
		return false
	}
	for p := text; p != nil; p = p.Link {
		a, ok := decodeStackAccess(p)
		if !ok {
			continue
		}
		q := nextInst(p)
		if q == nil {
			break
		}
		b, ok := decodeStackAccess(q)
		if !ok || a.pairAs != b.pairAs {
			continue
		}
		if a.base != b.base || a.name != b.name {
			continue
		}
		if a.reg == b.reg {
			// LDP with Rt1 == Rt2 is CONSTRAINED UNPREDICTABLE. (STP with
			// identical source registers would be fine, but spills never
			// store the same register twice, so don't bother.)
			continue
		}
		if a.isLoad && a.reg == a.base {
			// The first load overwrites the base register: executed
			// sequentially, the second load computes its address from the
			// just-loaded value, while LDP computes both addresses from
			// the original base. (The second load overwriting the base is
			// fine; no address depends on it.)
			continue
		}
		// Normally p becomes the paired instruction, and q goes away.
		keep, drop := p, q
		if q.Pos.IsStmt() == src.PosIsStmt {
			// q carries a statement boundary, and may also be registered
			// as an inline mark: genssa promotes instructions it reuses
			// as inline marks to statements. Reducing q to a 0-byte ANOP
			// would drop the statement from the line tables and violate
			// the invariant that inline marks are never zero-sized (they
			// are identified by PC). So keep q instead, unless the same
			// is true for p.
			if p.Pos.IsStmt() == src.PosIsStmt {
				continue
			}
			keep, drop = q, p
		}
		lo, hi := a, b
		if lo.off > hi.off {
			lo, hi = hi, lo
		}
		if hi.off != lo.off+lo.size {
			continue
		}
		// Fuse only when the result will encode as a single LDP/STP, whose
		// signed 7-bit immediate is scaled by the size of one register. For
		// 8-byte registers it covers offsets [-512, 504].
		// The assembler resolves a NAME_AUTO offset to off+framesize+8
		// (the 8 is the saved LR) and a NAME_PARAM offset to
		// off+framesize+24 or +32 depending on frame alignment padding —
		// or off+8 in a frameless leaf, which is not decided until
		// assembly, so a frameless PARAM must fit both. An out-of-range
		// LDP/STP needs an assembler-synthesized address (ADD + LDP),
		// which is no smaller than the original pair and serializes the
		// accesses through REGTMP.
		var biasLo, biasHi int64
		switch {
		case lo.name == obj.NAME_AUTO:
			// Autos exist only in functions with a frame, and their offsets
			// are negative from FP, so framesize+8 rebases them onto the
			// non-negative SP-relative range the LDP/STP immediate must reach.
			biasLo = framesize + 8
			biasHi = biasLo
		case framesize == 0:
			biasLo, biasHi = 8, 24
		case framesize%16 == 0:
			biasLo = framesize + 24
			biasHi = biasLo
		default:
			biasLo = framesize + 32
			biasHi = biasLo
		}
		encodable := func(off int64) bool {
			return off%lo.size == 0 && -64 <= off/lo.size && off/lo.size <= 63
		}
		if !encodable(lo.off+biasLo) || !encodable(lo.off+biasHi) {
			continue
		}
		if targetBetween(p, q) {
			continue
		}
		mem := obj.Addr{Type: obj.TYPE_MEM, Reg: lo.base, Offset: lo.off, Name: lo.name, Sym: lo.sym}
		regs := obj.Addr{Type: obj.TYPE_REGREG, Reg: lo.reg, Offset: int64(hi.reg)}
		keep.As = a.pairAs
		if a.isLoad {
			keep.From, keep.To = mem, regs
		} else {
			keep.From, keep.To = regs, mem
		}
		// Reduce drop to a 0-byte ANOP rather than unlinking it so that
		// references to it remain valid.
		obj.Nopout(drop)
	}
}
