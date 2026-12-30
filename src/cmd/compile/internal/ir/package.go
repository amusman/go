// Copyright 2020 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package ir

import (
	"internal/abi"

	"cmd/compile/internal/types"
	"cmd/internal/obj"
)

// A Package holds information about the package being compiled.
type Package struct {
	// Imports, listed in source order.
	// See golang.org/issue/31636.
	Imports []*types.Pkg

	// Init functions, listed in source order.
	Inits []*Func

	// Funcs contains all (instantiated) functions, methods, and
	// function literals to be compiled.
	Funcs []*Func

	// Externs holds constants, (non-generic) types, and variables
	// declared at package scope.
	Externs []*Name

	// AsmHdrDecls holds declared constants and struct types that should
	// be included in -asmhdr output. It's only populated when -asmhdr
	// is set.
	AsmHdrDecls []*Name

	// Cgo directives.
	CgoPragmas [][]string

	// Variables with //go:embed lines.
	Embeds []*Name

	// PluginExports holds exported functions and variables that are
	// accessible through the package plugin API. It's only populated
	// for -buildmode=plugin (i.e., compiling package main and -dynlink
	// is set).
	PluginExports []*Name

	// What the code generator needs of the package. Its workers must use
	// this in place of base.Ctxt, types.LocalPkg, and Syms, which belong to
	// the package that the frontend is working on.
	Ctxt  *obj.Link
	Local *types.Pkg
	Syms  *SymsStruct

	// GenDwarfInl is base.Flag.GenDwarfInl, or 0 when all functions with
	// inlined calls have been compiled.
	GenDwarfInl int

	// MethodTypes has the types that may have methods, except for pointers
	// to them. Only the frontend uses it.
	MethodTypes []*types.Type

	// tflags has the types whose TFlag the frontend has asked for.
	tflags map[*types.Type]bool

	// State of other packages of the compiler.
	Backend  any // *ssagen.state
	TypeData any // *reflectdata.state
	FuncSyms any // *staticdata.state
}

// TFlag returns t.TFlag() and lets p know it. Only the frontend may call it.
func (p *Package) TFlag(t *types.Type) abi.TFlag {
	if p.tflags == nil {
		p.tflags = make(map[*types.Type]bool)
	}
	p.tflags[t] = true
	return t.TFlag()
}

// KnowsTFlag reports whether the code generator can use t.TFlag(). It is the
// same in every compile of p: it depends neither on the packages that are
// compiled in the same process, nor on the order in which the workers run.
func (p *Package) KnowsTFlag(t *types.Type) bool { return p.tflags[t] }

// Linksym returns the linker symbol of n in the object file of p.
func (p *Package) Linksym(n *Name) *obj.LSym { return n.sym.LinksymIn(p.Ctxt) }

// LinksymABI returns the linker symbol of n with the given ABI in the object
// file of p.
func (p *Package) LinksymABI(n *Name, abi obj.ABI) *obj.LSym {
	return n.sym.LinksymABIIn(p.Ctxt, abi)
}
