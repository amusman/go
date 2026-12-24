// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ssacompile

import (
	"slices"
	"strings"
	"testing"

	"cmd/compile/internal/ir"
	"cmd/compile/internal/ssa"
	"cmd/compile/internal/ssa/ssaop"
	"cmd/compile/internal/types"
)

func TestSpillPair(t *testing.T) {
	// Each test is a block after register allocation. Every line is one of
	//
	//	name = const REG
	//	name = add REG arg         (arg is a value in a register)
	//	name = spill SLOT arg
	//	name = load REG arg        (arg is a spill)
	//	name = call
	//
	// Slots starting with p have pointers. Wide slots, which start with w, can
	// be next to other slots only if they are parts of the same variable.
	tests := []struct {
		name   string
		block  string
		want   string // order of the values afterwards
		chains string
	}{
		{
			name: "restores move up, spills move down",
			block: `
				a = const R0
				sa = spill s1 a
				b = const R1
				sb = spill s2 b
				call = call
				la = load R0 sa
				xa = add R2 la
				lb = load R1 sb
				xb = add R3 lb`,
			want:   "a b sa sb call la lb xa xb",
			chains: "s1,s2",
		},
		{
			name: "pointers and other values can be neighbors",
			block: `
				a = const R0
				sa = spill p1 a
				b = const R1
				sb = spill s2 b`,
			want:   "a b sa sb",
			chains: "p1,s2",
		},
		{
			name: "restore can't move over a use of its register",
			block: `
				a = const R0
				sa = spill s1 a
				call = call
				b = const R1
				sb = spill s2 b
				call2 = call
				la = load R0 sa
				xa = add R2 la
				lb = load R0 sb
				xb = add R3 lb`,
			want: "a sa call b sb call2 la xa lb xb",
		},
		{
			name: "restores meet in the middle",
			block: `
				a = const R0
				sa = spill s1 a
				call = call
				b = const R1
				sb = spill s2 b
				call2 = call
				la = load R0 sa
				c = const R1
				xc = add R3 c
				lb = load R1 sb
				xa = add R2 la
				xb = add R3 lb`,
			want:   "a sa call b sb call2 c xc la lb xa xb",
			chains: "s1,s2",
		},
		{
			name: "restore can't move over a spill to the same slot",
			block: `
				a = const R0
				sa = spill s1 a
				call = call
				b = const R1
				sb = spill s2 b
				call2 = call
				la = load R2 sa
				c = const R3
				sc = spill s2 c
				lc = load R4 sc
				xa = add R5 la`,
			want:   "a sa call b sb call2 c sc la lc xa",
			chains: "s1,s2",
		},
		{
			name: "nothing moves over calls",
			block: `
				a = const R0
				sa = spill s1 a
				call = call
				b = const R0
				sb = spill s2 b`,
			want: "a sa call b sb",
		},
		{
			name: "four restores use two pairs",
			block: `
				a = const R0
				sa = spill s1 a
				call = call
				b = const R0
				sb = spill s2 b
				call2 = call
				c = const R0
				sc = spill s3 c
				call3 = call
				d = const R0
				sd = spill s4 d
				call4 = call
				l1 = load R0 sa
				l2 = load R1 sd
				call5 = call
				l3 = load R0 sa
				x3 = add R4 l3
				l4 = load R1 sb
				l5 = load R2 sc
				l6 = load R3 sd`,
			want:   "a sa call b sb call2 c sc call3 d sd call4 l1 l2 call5 l3 l6 x3 l4 l5",
			chains: "s1,s4 s2,s3",
		},
		{
			name: "parts of one variable have fixed places",
			block: `
				a = const R0
				b = const R1
				c = const R2
				d = const R3
				sb = spill w+8 b
				sa = spill w+0 a
				sd = spill w+24 d
				sc = spill w+16 c`,
			want: "a b c d sb sa sd sc",
		},
		{
			name: "parts of one variable that are not adjacent",
			block: `
				a = const R0
				b = const R1
				sa = spill w+0 a
				x = add R2 b
				sb = spill w+16 b
				y = add R3 b
				sc = spill w+8 x`,
			want: "a b x sb y sa sc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testConfigARM64(t)
			intType := c.config.Types.Int64
			reg := func(name string) ssa.Location {
				for i := range c.config.Registers {
					if c.config.Registers[i].Name == name {
						return &c.config.Registers[i]
					}
				}
				t.Fatalf("no register %s", name)
				return nil
			}
			names := map[string]*ir.Name{}
			nameOf := map[*ir.Name]string{}
			slot := func(s string) ssa.Location {
				name, offset, _ := strings.Cut(s, "+")
				typ := intType
				switch s[0] {
				case 'p':
					typ = intType.PtrTo()
				case 'w':
					typ = types.NewArray(intType, 4)
					types.CalcSize(typ)
				}
				if names[name] == nil {
					names[name] = c.Temp(typ)
					nameOf[names[name]] = name
				}
				off := int64(0)
				for _, d := range offset {
					off = off*10 + int64(d-'0')
				}
				return ssa.LocalSlot{N: names[name], Type: intType, Off: off}
			}

			homes := map[string]ssa.Location{}
			mem := "mem"
			vals := []any{Valu("mem", ssaop.OpInitMem, types.TypeMem, 0, nil)}
			for line := range strings.Lines(strings.TrimSpace(tt.block)) {
				w := strings.Fields(line)
				name, op := w[0], w[2]
				switch op {
				case "const":
					vals = append(vals, Valu(name, ssaop.OpARM64MOVDconst, intType, 0, nil))
					homes[name] = reg(w[3])
				case "add":
					vals = append(vals, Valu(name, ssaop.OpARM64ADDconst, intType, 1, nil, w[4]))
					homes[name] = reg(w[3])
				case "spill":
					vals = append(vals, Valu(name, ssaop.OpStoreReg, intType, 0, nil, w[4]))
					homes[name] = slot(w[3])
				case "load":
					vals = append(vals, Valu(name, ssaop.OpLoadReg, intType, 0, nil, w[4]))
					homes[name] = reg(w[3])
				case "call":
					vals = append(vals, Valu(name, ssaop.OpARM64CALLstatic, types.TypeMem, 0, AuxCallLSym("_"), mem))
					mem = name
				default:
					t.Fatalf("bad op %s", op)
				}
			}
			vals = append(vals, Exit(mem))
			f := c.Fun("entry", Bloc("entry", vals...))
			for name, l := range homes {
				f.f.SetHome(f.values[name], l)
			}
			// Make sure that all values have an entry.
			for _, v := range f.values {
				f.f.SetHome(v, f.f.GetHome(v.ID))
			}

			spillPair(f.f)

			var got []string
			for _, v := range f.blocks["entry"].Values {
				for name, x := range f.values {
					if x == v && name != "mem" {
						got = append(got, name)
					}
				}
			}
			if got := strings.Join(got, " "); got != tt.want {
				t.Errorf("wrong order\ngot  %s\nwant %s", got, tt.want)
			}
			var chains []string
			for _, chain := range f.f.SpillSlotChains {
				var s []string
				for _, n := range chain {
					s = append(s, nameOf[n])
				}
				slices.Sort(s) // the direction doesn't matter
				chains = append(chains, strings.Join(s, ","))
			}
			slices.Sort(chains)
			if got := strings.Join(chains, " "); got != tt.chains {
				t.Errorf("got chains %q, want %q", got, tt.chains)
			}
		})
	}
}
