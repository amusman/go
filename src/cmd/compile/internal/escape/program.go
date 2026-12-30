// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package escape

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"slices"
)

// A Program analyzes all functions of a program in a merged compile.
//
// An interface call can reach the methods of all types that have the methods
// of the interface. What it does with an argument is the union of what they
// do.
//
// The functions are analyzed bottom up. A group of functions that call each
// other, directly or through interfaces, is analyzed together: each batch of
// functions has its own data-flow graph, as always, but the graphs stay open.
// At first, calls of functions in the group let nothing escape. The solver
// adds what it learns about the functions to the graphs of the callers, until
// nothing changes. This terminates because flows are only added.
type Program struct {
	enter func(pkg int) // makes a package the current one
	cur   int           // the current package, or -1

	oracles []map[*ir.Func]*ir.ReassignOracle // by package

	nodes  []*node // of the functions
	nodeOf map[*ir.Func]*node
	groups map[*types.Sym]*node // of the functions that can be called by name

	seenTypes map[*types.Type]bool
	methods   map[string][]*methodSet
	keys      map[*types.Field]string
	ifaces    map[string]*node
	ifaceOf   map[*types.Field]map[*types.Type]*node

	// For the strongly connected components.
	visitgen int
	stack    []*node
	visitFn  func(*ir.Func)
	open     []*openBatch // of the current component
}

// A node of the call graph is a function, a group with the copies of a
// function, or a method of an interface.
//
// Each package that needs a wrapper or an instantiation has a copy, and the
// linker keeps any of them.
type node struct {
	fn  *ir.Func // or nil
	pkg int      // of fn

	succ    []*node // copies of a function, or targets of an interface method
	unknown bool    // an interface method with unknown targets

	// What a group or an interface method does with its parameters.
	leaks    []leaks // by index in RecvParams, union over succ
	open     bool    // in the component that is analyzed
	final    bool    // leaks doesn't change any more
	users    []*node // the group of a function, or the interface methods of a group
	deferred []*deferredArg

	index, low int
	onStack    bool
}

// A deferredArg is an argument of a call whose callee isn't final. The flows
// from loc are added when they become known.
type deferredArg struct {
	b     *batch
	param int // index in RecvParams
	loc   *location
	ks    []hole // for the results of the call
}

type openBatch struct {
	*batch
	fns   []*ir.Func
	nodes []*node // of fns, except for closures
	pkg   int
	dirty bool
}

// A methodSet has the methods of a type that can be in an interface.
type methodSet struct {
	syms map[string][]*types.Sym // by method key; empty if not known
}

// program is the program that is analyzed, or nil.
var program *Program

func NewProgram(enter func(pkg int)) *Program {
	return &Program{
		enter:     enter,
		cur:       -1,
		nodeOf:    make(map[*ir.Func]*node),
		groups:    make(map[*types.Sym]*node),
		seenTypes: make(map[*types.Type]bool),
		methods:   make(map[string][]*methodSet),
		keys:      make(map[*types.Field]string),
		ifaces:    make(map[string]*node),
		ifaceOf:   make(map[*types.Field]map[*types.Type]*node),
	}
}

// AddPackage adds the current package. The types are all types with methods
// that the package knows, except for pointers to them.
func (p *Program) AddPackage(funcs []*ir.Func, typs []*types.Type) {
	pkg := len(p.oracles)
	p.oracles = append(p.oracles, make(map[*ir.Func]*ir.ReassignOracle))
	for _, fn := range funcs {
		if !fn.IsClosure() {
			p.nodes = append(p.nodes, p.addFunc(fn, pkg))
		}
	}

	for _, t := range typs {
		if t.IsInterface() || t.HasShape() || p.seenTypes[t] {
			continue
		}
		p.seenTypes[t] = true
		p.addType(t)
	}
}

func (p *Program) addFunc(fn *ir.Func, pkg int) *node {
	g := p.groups[fn.Sym()]
	if g == nil || fn.ABIWrapper() {
		g = new(node)
		g.leaks = make([]leaks, len(fn.Type().RecvParams()))
	}
	if !fn.ABIWrapper() { // it has the symbol of the function that it calls
		p.groups[fn.Sym()] = g
	}
	n := &node{fn: fn, pkg: pkg, users: []*node{g}}
	g.succ = append(g.succ, n)
	p.nodeOf[fn] = n
	return n
}

func (p *Program) addType(t *types.Type) {
	typecheck.CalcMethods(t)
	// The dynamic type can be t or *t. The itab for t has the methods with
	// pointer receivers, unless t is pointer-shaped.
	ptr := types.NewPtr(t)
	s := &methodSet{syms: make(map[string][]*types.Sym)}
	for _, m := range t.AllMethods() {
		var syms []*types.Sym
		if !t.NotInHeap() {
			sym, _ := ir.MethodSym(ptr, m)
			syms = append(syms, sym)
			if types.IsDirectIface(t) && types.IsMethodApplicable(t, m) {
				sym, _ := ir.MethodSym(t, m)
				syms = append(syms, sym)
			}
		}
		key := p.key(m)
		s.syms[key] = syms
		p.methods[key] = append(p.methods[key], s)
	}
}

// key returns a string that is the same for methods with the same name and
// signature.
func (p *Program) key(m *types.Field) string {
	if k, ok := p.keys[m]; ok {
		return k
	}
	name := m.Sym.Name
	if !types.IsExported(name) {
		name = m.Sym.Pkg.Path + "." + name
	}
	k := name + " " + typecheck.NewMethodType(m.Type, nil).LinkString()
	p.keys[m] = k
	return k
}

// ifaceMethod returns the node of the method that an interface call calls.
func (p *Program) ifaceMethod(call *ir.CallExpr) *node {
	sel := call.Fun.(*ir.SelectorExpr)
	t, m := sel.X.Type(), sel.Selection
	if im, ok := p.ifaceOf[m][t]; ok {
		return im
	}

	var im *node
	if !t.IsInterface() || t.HasShape() {
		im = &node{unknown: true}
	} else {
		mkey := p.key(m)
		id := mkey
		var keys []string
		for _, f := range t.AllMethods() {
			keys = append(keys, p.key(f))
			id += "\n" + p.key(f)
		}
		im = p.ifaces[id]
		if im == nil {
			im = p.newIfaceMethod(mkey, keys)
			if im.unknown {
				im.succ = nil
			}
			im.leaks = make([]leaks, 1+m.Type.NumParams())
			for _, g := range im.succ {
				if len(g.leaks) != len(im.leaks) {
					base.FatalfAt(call.Pos(), "methods of %v don't match", call.Fun)
				}
				for i, l := range g.leaks {
					im.leaks[i].union(l)
				}
				g.users = append(g.users, im)
			}
			p.ifaces[id] = im
		}
	}
	if p.ifaceOf[m] == nil {
		p.ifaceOf[m] = make(map[*types.Type]*node)
	}
	p.ifaceOf[m][t] = im
	return im
}

func (p *Program) newIfaceMethod(mkey string, keys []string) *node {
	im := new(node)
	seen := make(map[*node]bool)
types:
	for _, s := range p.methods[mkey] {
		for _, k := range keys {
			if _, ok := s.syms[k]; !ok {
				continue types
			}
		}
		if len(s.syms[mkey]) == 0 {
			im.unknown = true
		}
		for _, sym := range s.syms[mkey] {
			g := p.groups[sym]
			if g == nil {
				im.unknown = true // no package has it
			} else if !seen[g] {
				seen[g] = true
				im.succ = append(im.succ, g)
			}
		}
	}
	if len(im.succ) == 0 {
		im.unknown = true
	}
	return im
}

// Run analyzes the program.
func (p *Program) Run() {
	program = p
	defer func() { program = nil }()

	// The batches are the same as those of Funcs.
	p.visitFn = ir.BottomUpVisitor(func(list []*ir.Func, recursive bool) {
		list = slices.Clone(list) // the visitor reuses it
		b := &openBatch{fns: list, batch: new(batch), dirty: true}
		b.members = make(map[*ir.Func]bool)
		for _, fn := range list {
			b.members[fn] = true
			if !fn.IsClosure() {
				n := p.nodeOf[fn]
				if n == nil {
					// Another package has this function and compiles
					// it. This copy isn't compiled.
					g := &node{leaks: make([]leaks, len(fn.Type().RecvParams()))}
					n = &node{fn: fn, pkg: p.cur, users: []*node{g}}
					p.nodeOf[fn] = n
				}
				b.pkg = n.pkg
				b.nodes = append(b.nodes, n)
			}
		}
		old := p.cur
		p.enterPkg(b.pkg)
		b.build(list, p.oracles[b.pkg])
		p.enterPkg(old)
		p.open = append(p.open, b)
	})

	for _, n := range p.nodes {
		if n.index == 0 {
			p.visit(n)
		}
	}
}

func (p *Program) enterPkg(pkg int) {
	if pkg != p.cur {
		p.enter(pkg)
		p.cur = pkg
	}
}

// visit finds the strongly connected components that can be reached from n,
// and analyzes them bottom up.
func (p *Program) visit(n *node) {
	p.visitgen++
	n.index, n.low = p.visitgen, p.visitgen
	n.onStack = true
	p.stack = append(p.stack, n)

	succ := n.succ
	if n.fn != nil {
		p.enterPkg(n.pkg)
		succ = p.callees(n.fn)
	}
	for _, s := range succ {
		if s.index == 0 {
			p.visit(s)
			n.low = min(n.low, s.low)
		} else if s.onStack {
			n.low = min(n.low, s.index)
		}
	}

	if n.low == n.index {
		i := len(p.stack) - 1
		for p.stack[i] != n {
			i--
		}
		comp := p.stack[i:]
		p.stack = p.stack[:i]
		for _, x := range comp {
			x.onStack = false
		}
		p.analyze(comp)
	}
}

// callees returns what fn and its closures refer to.
func (p *Program) callees(fn *ir.Func) []*node {
	var list []*node
	seen := make(map[*node]bool)
	add := func(n *node) {
		if n != nil && !seen[n] {
			seen[n] = true
			list = append(list, n)
		}
	}
	addName := func(name *ir.Name) {
		g := p.groups[name.Sym()]
		if g == nil {
			// The package doesn't compile this function, but it is analyzed
			// like the others.
			if fn, ok := name.Defn.(*ir.Func); ok && !fn.IsClosure() {
				g = p.addFunc(fn, p.cur).users[0]
			}
		}
		add(g)
	}
	var visit func(n ir.Node)
	visit = func(n ir.Node) {
		switch n.Op() {
		case ir.ONAME:
			if n := n.(*ir.Name); n.Class == ir.PFUNC {
				addName(n)
			}
		case ir.ODOTMETH, ir.OMETHVALUE, ir.OMETHEXPR:
			if name := ir.MethodExprName(n); name != nil {
				addName(name)
			}
		case ir.OCLOSURE:
			ir.Visit(n.(*ir.ClosureExpr).Func, visit)
		case ir.OCALLINTER:
			add(p.ifaceMethod(n.(*ir.CallExpr)))
		}
	}
	ir.Visit(fn, visit)
	return list
}

// analyze analyzes the functions of a strongly connected component.
func (p *Program) analyze(comp []*node) {
	p.open = nil
	for _, n := range comp {
		n.open = true
	}
	for _, n := range slices.Backward(comp) {
		if n.fn != nil {
			p.enterPkg(n.pkg)
			p.visitFn(n.fn)
		}
	}

	for changed := true; changed; {
		changed = false
		for _, b := range p.open {
			if !b.dirty {
				continue
			}
			b.dirty = false
			changed = true
			p.enterPkg(b.pkg)
			b.walkAll()
			// Not b.fns: build can remove the last captured variable of a
			// closure, and then IsClosure is false.
			for _, n := range b.nodes {
				for i, param := range n.fn.Type().RecvParams() {
					n.users[0].add(i, b.currentLeaks(n.fn, 1+i, param))
				}
			}
		}
		for _, b := range p.open {
			b.dirty = b.dirty || b.batch.changed
			b.batch.changed = false
		}
	}

	for _, b := range p.open {
		p.enterPkg(b.pkg)
		b.finish(b.fns)
	}
	for _, n := range comp {
		n.open = false
		n.final = true
		n.deferred = nil
		if n.fn != nil || len(n.succ) < 2 || n.succ[0].fn == nil {
			continue
		}
		// The tags of all copies get the union.
		for _, c := range n.succ {
			for i, param := range c.fn.Type().RecvParams() {
				if param.Type.HasPointers() {
					l := n.leaks[i]
					l.Optimize()
					param.Note = l.Encode()
				}
			}
		}
	}
	p.open = nil
}

// add adds flows of a parameter to a group or interface method, and to the
// graphs of the callers.
func (n *node) add(param int, x leaks) {
	old := n.leaks[param]
	n.leaks[param].union(x)
	if n.leaks[param] == old {
		return
	}
	for _, d := range n.deferred {
		if d.param == param {
			d.flow(old, n.leaks[param])
			d.b.changed = true
		}
	}
	for _, u := range n.users {
		u.add(param, n.leaks[param])
	}
}

// flow adds the flows that l has in addition to old.
func (d *deferredArg) flow(old, l leaks) {
	add := func(k hole, old, derefs int) {
		if derefs >= 0 && derefs != old {
			d.b.flow(k.shift(derefs), d.loc)
		}
	}
	add(d.b.heapHole(), old.Heap(), l.Heap())
	add(d.b.mutatorHole(), old.Mutator(), l.Mutator())
	add(d.b.calleeHole(), old.Callee(), l.Callee())
	if d.ks != nil {
		for i := range numEscResults {
			if l.Result(i) >= 0 {
				add(d.ks[i], old.Result(i), l.Result(i))
			}
		}
	}
}

// argHole returns the hole for an argument of a call of n, with the results
// flowing to ks.
func (e *escape) argHole(ks []hole, n *node, param int) hole {
	if n.unknown || !n.open && !n.final {
		return e.heapHole()
	}
	if n.final {
		return e.leaksHole(ks, n.leaks[param])
	}
	d := &deferredArg{b: e.batch, param: param, loc: e.newLoc(nil, false), ks: ks}
	d.flow(leaks{}, n.leaks[param])
	n.deferred = append(n.deferred, d)
	return d.loc.asHole()
}

// currentLeaks returns what is known about a parameter of a function in b.
func (b *batch) currentLeaks(fn *ir.Func, narg int, f *types.Field) leaks {
	switch {
	case !f.Type.HasPointers():
		return leaks{}
	case len(fn.Body) == 0:
		return parseLeaks(b.paramTag(fn, narg, f))
	case f.Sym == nil || f.Sym.IsBlank():
		return leaks{}
	}
	return b.oldLoc(f.Nname.(*ir.Name)).paramEsc
}

// union adds the flows in x to l.
func (l *leaks) union(x leaks) {
	for i := range x {
		if d := x.get(i); d >= 0 {
			l.add(i, d)
		}
	}
}
