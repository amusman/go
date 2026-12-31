// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package sink moves allocations into the branch that uses them.
//
// Inlining a call like
//
//	assert(p.id == id, "expected %v, got %v", id, p.id)
//
// leaves the allocation of the arguments outside of the branch that prints
// them:
//
//	args := []any{id, p.id}
//	if !cond {
//		panic(fmt.Sprintf(format, args...))
//	}
//
// This pass moves the assignment into the branch. Only the allocation moves:
// operands that can have side effects or change in between are evaluated into
// temporaries where the assignment was.
package sink

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"fmt"
)

// Funcs applies the pass to fns.
func Funcs(fns []*ir.Func) {
	if base.Flag.N != 0 || base.Debug.Sink == 0 {
		return
	}
	for _, fn := range fns {
		s := &sinker{fn: fn}
		if !s.collect() {
			continue
		}
		for _, n := range fn.Body {
			s.stmt(n)
		}
		s.list(&fn.Body)
	}
}

type sinker struct {
	fn *ir.Func

	uses    map[*ir.Name]int  // occurrences, without declarations
	changed map[*ir.Name]bool // can have more than one value
	alloc   map[*ir.Name]bool // assigned once, with an allocation
}

// collect fills the maps, and reports whether there is something to do.
func (s *sinker) collect() bool {
	s.uses = make(map[*ir.Name]int)
	s.changed = make(map[*ir.Name]bool)
	s.alloc = make(map[*ir.Name]bool)
	assigned := make(map[*ir.Name]bool)
	assign := func(x ir.Node, def bool) {
		if x == nil {
			return
		}
		if n, ok := ir.OuterValue(x).(*ir.Name); ok {
			n = n.Canonical()
			if assigned[n] || n != x || n.Class != ir.PAUTO || !def {
				s.changed[n] = true
			}
			assigned[n] = true
		}
	}

	any := false
	var do func(n ir.Node) bool
	do = func(n ir.Node) bool {
		switch n.Op() {
		case ir.ONAME:
			s.uses[n.(*ir.Name).Canonical()]++
			return false
		case ir.ODCL:
			return false
		case ir.OCLOSURE:
			for _, cv := range n.(*ir.ClosureExpr).Func.ClosureVars {
				outer := cv.Canonical()
				s.uses[outer]++
				if !cv.Byval() {
					s.changed[outer] = true
				}
			}
		case ir.OADDR:
			assign(n.(*ir.AddrExpr).X, false)
			if x, ok := ir.OuterValue(n.(*ir.AddrExpr).X).(*ir.Name); ok {
				s.changed[x.Canonical()] = true
			}
		case ir.OAS:
			n := n.(*ir.AssignStmt)
			assign(n.X, n.Def)
			if x, ok := n.X.(*ir.Name); ok && n.Y != nil && allocates(n.Y) {
				s.alloc[x] = true
				any = true
			}
		case ir.OASOP:
			assign(n.(*ir.AssignOpStmt).X, false)
		case ir.OAS2, ir.OAS2DOTTYPE, ir.OAS2FUNC, ir.OAS2MAPR, ir.OAS2RECV, ir.OSELRECV2:
			n := n.(*ir.AssignListStmt)
			for i, x := range n.Lhs {
				assign(x, n.Def)
				if x, ok := x.(*ir.Name); ok && n.Op() == ir.OAS2 && allocates(n.Rhs[i]) {
					s.alloc[x] = true
					any = true
				}
			}
		case ir.ORANGE:
			n := n.(*ir.RangeStmt)
			assign(n.Key, false)
			assign(n.Value, false)
		}
		ir.DoChildrenWithHidden(n, do)
		return false
	}
	for _, n := range s.fn.Body {
		do(n)
	}
	return any
}

// allocates reports whether n is an expression that allocates memory and has
// no other effect, apart from its operands.
func allocates(n ir.Node) bool {
	switch n.Op() {
	case ir.OCONVIFACE:
		x := n.(*ir.ConvExpr).X
		return !x.Type().IsInterface() && !ir.IsConstNode(x) && !types.IsDirectIface(x.Type()) || allocates(x)
	case ir.OSLICELIT:
		return len(n.(*ir.CompLitExpr).List) > 0
	case ir.OPTRLIT:
		return true
	case ir.OCONVNOP, ir.OPAREN:
		return len(n.Init()) == 0 && allocates(operand(n))
	}
	return false
}

func operand(n ir.Node) ir.Node {
	switch n := n.(type) {
	case *ir.ConvExpr:
		return n.X
	case *ir.ParenExpr:
		return n.X
	}
	base.Fatalf("unexpected node %v", n)
	return nil
}

const maxCopy = 128 // size of an operand

// movable reports whether the allocation n can move.
func (s *sinker) movable(n ir.Node) bool {
	if len(n.Init()) != 0 {
		return false
	}
	switch n.Op() {
	case ir.OCONVIFACE, ir.OCONVNOP:
		return s.movable(n.(*ir.ConvExpr).X)
	case ir.OPAREN:
		return s.movable(n.(*ir.ParenExpr).X)
	case ir.OPTRLIT:
		return s.movable(n.(*ir.AddrExpr).X)
	case ir.OSLICELIT, ir.OARRAYLIT, ir.OSTRUCTLIT:
		for _, x := range n.(*ir.CompLitExpr).List {
			switch x := x.(type) {
			case *ir.KeyExpr:
				if !s.movable(x.Value) {
					return false
				}
			case *ir.StructKeyExpr:
				if !s.movable(x.Value) {
					return false
				}
			default:
				if !s.movable(x) {
					return false
				}
			}
		}
		return true
	}
	t := n.Type()
	if t != nil {
		types.CalcSize(t)
	}
	return t != nil && !t.IsUntyped() && t.Size() <= maxCopy
}

// capture replaces the operands of the allocation that must be evaluated
// before it moves. It appends assignments to init.
func (s *sinker) capture(n ir.Node, init *ir.Nodes) ir.Node {
	switch n.Op() {
	case ir.OCONVIFACE, ir.OCONVNOP:
		n := n.(*ir.ConvExpr)
		n.X = s.capture(n.X, init)
		return n
	case ir.OPAREN:
		n := n.(*ir.ParenExpr)
		n.X = s.capture(n.X, init)
		return n
	case ir.OPTRLIT:
		n := n.(*ir.AddrExpr)
		n.X = s.capture(n.X, init)
		return n
	case ir.OSLICELIT, ir.OARRAYLIT, ir.OSTRUCTLIT:
		list := n.(*ir.CompLitExpr).List
		for i, x := range list {
			switch x := x.(type) {
			case *ir.KeyExpr:
				x.Value = s.capture(x.Value, init)
			case *ir.StructKeyExpr:
				x.Value = s.capture(x.Value, init)
			default:
				list[i] = s.capture(x, init)
			}
		}
		return n
	case ir.OLITERAL, ir.ONIL, ir.OMETHEXPR:
		return n
	case ir.ONAME:
		n := n.(*ir.Name)
		if n.Class == ir.PFUNC || n.Class == ir.PAUTO && !n.IsClosureVar() && !s.changed[n] {
			return n
		}
	}
	tmp := typecheck.TempAt(n.Pos(), s.fn, n.Type())
	as := ir.NewAssignStmt(n.Pos(), tmp, n)
	as.Def = true
	tmp.Defn = as
	init.Append(typecheck.Stmt(s.fn, ir.NewDecl(n.Pos(), ir.ODCL, tmp)), typecheck.Stmt(s.fn, as))
	s.uses[tmp] = 2
	return tmp
}

// count returns the number of occurrences of v in n.
func (s *sinker) count(v *ir.Name, n ir.Node) int {
	c := 0
	var do func(n ir.Node) bool
	do = func(n ir.Node) bool {
		switch n.Op() {
		case ir.ONAME:
			if n.(*ir.Name).Canonical() == v {
				c++
			}
			return false
		case ir.ODCL:
			return false
		case ir.OCLOSURE:
			for _, cv := range n.(*ir.ClosureExpr).Func.ClosureVars {
				if cv.Canonical() == v {
					c++
				}
			}
		}
		ir.DoChildrenWithHidden(n, do)
		return false
	}
	do(n)
	return c
}

func (s *sinker) countList(v *ir.Name, l ir.Nodes) int {
	c := 0
	for _, n := range l {
		c += s.count(v, n)
	}
	return c
}

// sinkable reports whether v = y can move, if there is a better place.
func (s *sinker) sinkable(v, y ir.Node) bool {
	n, ok := v.(*ir.Name)
	if !ok || y == nil || n.Class != ir.PAUTO || n.IsClosureVar() || n.Curfn != s.fn {
		return false
	}
	if x, ok := y.(*ir.Name); ok {
		// A parameter that gets the allocation.
		return s.alloc[x] && s.uses[x] == 2 && !s.changed[x]
	}
	return allocates(y) && s.movable(y)
}

// list moves assignments in a statement list whose nested lists are done.
func (s *sinker) list(l *ir.Nodes) {
	for i := len(*l) - 1; i >= 0; i-- {
		switch n := (*l)[i].(type) {
		case *ir.AssignStmt:
			if n.Op() == ir.OAS && s.sinkable(n.X, n.Y) {
				v := n.X.(*ir.Name)
				to := s.place(v, (*l)[i+1:], s.uses[v]-1)
				s.trace(v, to != nil)
				if to != nil {
					init := ir.TakeInit(n)
					n.Y = s.capture(n.Y, &init)
					to.Prepend(n)
					s.replace(l, i, init)
				}
			}
		case *ir.AssignListStmt:
			if n.Op() != ir.OAS2 || !n.Def {
				continue
			}
			for j := len(n.Lhs) - 1; j >= 0; j-- {
				if !s.sinkable(n.Lhs[j], n.Rhs[j]) {
					continue
				}
				v := n.Lhs[j].(*ir.Name)
				to := s.place(v, (*l)[i+1:], s.uses[v]-1)
				s.trace(v, to != nil)
				if to == nil {
					continue
				}
				// The operands are evaluated in the same statement, in order.
				var init ir.Nodes
				as := ir.NewAssignStmt(n.Pos(), v, s.capture(n.Rhs[j], &init))
				as.Def = true
				v.Defn = as
				to.Prepend(typecheck.Stmt(s.fn, as))

				var lhs, rhs []ir.Node
				var dcls ir.Nodes
				for _, x := range init {
					if as, ok := x.(*ir.AssignStmt); ok {
						as.X.(*ir.Name).Defn = n
						lhs = append(lhs, as.X)
						rhs = append(rhs, as.Y)
					} else {
						dcls.Append(x)
					}
				}
				n.Lhs = append(append(append(ir.Nodes{}, n.Lhs[:j]...), lhs...), n.Lhs[j+1:]...)
				n.Rhs = append(append(append(ir.Nodes{}, n.Rhs[:j]...), rhs...), n.Rhs[j+1:]...)
				n.PtrInit().Append(dcls...)
			}
			if len(n.Lhs) == 0 {
				s.replace(l, i, n.Init())
			}
		}
	}
}

func (s *sinker) replace(l *ir.Nodes, i int, with ir.Nodes) {
	*l = append(append(append(ir.Nodes{}, (*l)[:i]...), with...), (*l)[i+1:]...)
}

// stmt applies the pass to the statement lists in n.
func (s *sinker) stmt(n ir.Node) {
	var do func(n ir.Node) bool
	do = func(n ir.Node) bool {
		if n.Op() == ir.OCLOSURE {
			return false // done as a function
		}
		ir.DoChildren(n, do)
		switch n := n.(type) {
		case *ir.BlockStmt:
			s.list(&n.List)
		case *ir.IfStmt:
			s.list(&n.Body)
			s.list(&n.Else)
		case *ir.ForStmt:
			s.list(&n.Body)
		case *ir.RangeStmt:
			s.list(&n.Body)
		case *ir.CaseClause:
			s.list(&n.Body)
		case *ir.CommClause:
			s.list(&n.Body)
		case *ir.InlinedCallExpr:
			// The parameters are assigned in the init list.
			n.Body.Prepend(ir.TakeInit(n)...)
			s.list(&n.Body)
		}
		return false
	}
	do(n)
}

// place returns the list in l to whose start an assignment of v can move, if
// that list isn't always executed, or nil. All uses must be in there.
func (s *sinker) place(v *ir.Name, l ir.Nodes, uses int) *ir.Nodes {
	if uses <= 0 {
		return nil
	}
	for _, n := range l {
		if n.Op() == ir.OLABEL {
			return nil
		}
		c := s.count(v, n)
		if c == 0 {
			continue
		}
		if c != uses {
			return nil
		}
		return s.placeIn(v, n, uses)
	}
	return nil
}

func (s *sinker) placeIn(v *ir.Name, n ir.Node, uses int) *ir.Nodes {
	in := func(l *ir.Nodes) *ir.Nodes {
		if s.countList(v, *l) != uses {
			return nil
		}
		if to := s.place(v, *l, uses); to != nil {
			return to
		}
		return l
	}
	switch n := n.(type) {
	case *ir.IfStmt:
		if to := in(&n.Body); to != nil {
			return to
		}
		return in(&n.Else)
	case *ir.SwitchStmt:
		for _, c := range n.Cases {
			if to := in(&c.Body); to != nil {
				return to
			}
		}
	case *ir.BlockStmt:
		if s.countList(v, n.List) == uses {
			return s.place(v, n.List, uses)
		}
	case *ir.InlinedCallExpr:
		if s.countList(v, n.Body) == uses {
			return s.place(v, n.Body, uses)
		}
	case *ir.AssignStmt:
		if n.Y != nil && s.count(v, n.Y) == uses {
			return s.placeIn(v, n.Y, uses)
		}
	case *ir.AssignListStmt:
		if n.Op() == ir.OAS2FUNC || n.Op() == ir.OAS2 && len(n.Rhs) == 1 {
			return s.placeIn(v, n.Rhs[0], uses)
		}
	case *ir.ConvExpr:
		return s.placeIn(v, n.X, uses)
	}
	return nil
}

func (s *sinker) trace(v *ir.Name, moved bool) {
	if base.Debug.Sink > 1 {
		what := "stays"
		if moved {
			what = "moves"
		}
		fmt.Printf("%v: sink: %v %s\n", base.FmtPos(v.Pos()), v, what)
	}
}
