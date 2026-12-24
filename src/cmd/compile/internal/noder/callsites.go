// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package noder

import (
	"strings"

	"cmd/compile/internal/base"
	"cmd/compile/internal/syntax"
	"cmd/compile/internal/types2"
)

// This file counts the call sites of the functions of a program.
//
// Writing a stub lists the calls in the source code of each function. The
// merged compile adds them up, for the functions that the program can
// reach. The numbers are only used by an inlining heuristic, so they need
// not be exact: a call that is missed means that inlining duplicates the
// function.

// A CallSummary lists what a function uses. Functions are named like their
// types.Sym, with the package path.
type CallSummary struct {
	Name    string
	Root    bool     `json:",omitempty"` // used in a way that isn't listed
	Loop    bool     `json:",omitempty"` // has a loop
	Calls   []string `json:",omitempty"` // for each call, the function
	Refs    []string `json:",omitempty"` // functions used in another way
	Methods []string `json:",omitempty"` // names of called interface methods
}

// summarizeCalls returns the summaries of the local package's functions.
// The first one stands for the initialization of the package.
func summarizeCalls(noders []*noder, info *types2.Info) []CallSummary {
	linknamed := make(map[string]bool)
	for _, p := range noders {
		for _, l := range p.linknames {
			linknamed[l.local] = true
		}
	}

	sums := []CallSummary{{Name: base.Ctxt.Pkgpath + ".init", Root: true}}
	for _, p := range noders {
		for _, decl := range p.file.DeclList {
			fn, ok := decl.(*syntax.FuncDecl)
			if !ok {
				sums[0].add(decl, info, false)
				continue
			}
			if fn.Body == nil {
				continue
			}
			obj, _ := info.Defs[fn.Name].(*types2.Func)
			if obj == nil { // blank
				continue
			}
			if fn.Recv == nil && fn.Name.Value == "init" {
				sums[0].add(fn.Body, info, false)
				continue
			}
			name, generic := callSiteName(obj)
			s := CallSummary{Name: name}
			s.Root = linknamed[fn.Name.Value] || name == "main.main"
			s.add(fn.Body, info, generic)
			sums = append(sums, s)
		}
	}
	return sums
}

// add adds what n uses. In a generic function each call counts twice, since
// there can be several instantiations.
func (s *CallSummary) add(n syntax.Node, info *types2.Info, generic bool) {
	called := make(map[*syntax.Name]bool)
	refs := make(map[string]bool)
	methods := make(map[string]bool)
	syntax.Inspect(n, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.ForStmt:
			s.Loop = true
		case *syntax.CallExpr:
			fun := syntax.Unparen(n.Fun)
			if x, ok := fun.(*syntax.IndexExpr); ok {
				fun = syntax.Unparen(x.X)
			}
			switch fun := fun.(type) {
			case *syntax.Name:
				called[fun] = true
			case *syntax.SelectorExpr:
				called[fun.Sel] = true
			}
		case *syntax.Name:
			fn, ok := info.Uses[n].(*types2.Func)
			if !ok || fn.Pkg() == nil {
				break
			}
			if recv := fn.Signature().Recv(); recv != nil && types2.IsInterface(recv.Type()) {
				if !methods[fn.Name()] {
					methods[fn.Name()] = true
					s.Methods = append(s.Methods, fn.Name())
				}
				break
			}
			name, _ := callSiteName(fn)
			if called[n] {
				s.Calls = append(s.Calls, name)
				if generic {
					s.Calls = append(s.Calls, name)
				}
			} else if !refs[name] {
				refs[name] = true
				s.Refs = append(s.Refs, name)
			}
		}
		return true
	})
}

// callSiteName returns the name of fn in summaries, and whether it is
// generic.
func callSiteName(fn *types2.Func) (name string, generic bool) {
	fn = fn.Origin()
	sig := fn.Signature()
	name = fn.Name()
	generic = sig.TypeParams().Len() > 0
	if recv := sig.Recv(); recv != nil {
		typ := types2.Unalias(recv.Type())
		ptr, isPtr := typ.(*types2.Pointer)
		if isPtr {
			typ = types2.Unalias(ptr.Elem())
		}
		if named, ok := typ.(*types2.Named); ok {
			generic = named.TypeParams().Len() > 0
			if isPtr {
				name = "(*" + named.Obj().Name() + ")." + name
			} else {
				name = named.Obj().Name() + "." + name
			}
		}
	}
	return fn.Pkg().Path() + "." + name, generic
}

// withoutTypeArgs removes the type arguments from the name of an instance.
func withoutTypeArgs(name string) string {
	var b strings.Builder
	depth := 0
	for _, c := range name {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		default:
			if depth == 0 {
				b.WriteRune(c)
			}
		}
	}
	return b.String()
}

// manyCallSites is a number that is too large for any optimization.
const manyCallSites = 1 << 20

// countCallSites counts the calls of each function in the code that the
// program can reach. It also returns the functions that have a loop.
func countCallSites(stubs []*Stub) (count map[string]int, loops map[string]bool) {
	loops = make(map[string]bool)
	sums := make(map[string]*CallSummary)
	byMethod := make(map[string][]*CallSummary) // by name of the method

	reached := make(map[*CallSummary]bool)
	var todo []*CallSummary
	reach := func(s *CallSummary) {
		if s != nil && !reached[s] {
			reached[s] = true
			todo = append(todo, s)
		}
	}

	for _, stub := range stubs {
		for i := range stub.Calls {
			s := &stub.Calls[i]
			sums[s.Name] = s
			if s.Loop {
				loops[s.Name] = true
			}
			if name, ok := methodName(s.Name[len(stub.PkgPath)+1:]); ok {
				byMethod[name] = append(byMethod[name], s)
			}
			if s.Root {
				reach(s)
			}
		}
	}

	count = make(map[string]int)
	for len(todo) > 0 {
		s := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		for _, name := range s.Calls {
			if name == s.Name {
				// Inlining a call of a recursive function
				// leaves the call in its body.
				count[name] += manyCallSites
			}
			count[name]++
			reach(sums[name])
		}
		for _, name := range s.Refs {
			reach(sums[name])
		}
		for _, name := range s.Methods {
			// It could be a method of any type.
			for _, m := range byMethod[name] {
				reach(m)
			}
			delete(byMethod, name)
		}
	}

	return count, loops
}

// methodName returns the name of the method that the name of a function
// ends with, if it is one.
func methodName(name string) (string, bool) {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '.' {
			return name[i+1:], true
		}
	}
	return "", false
}
