// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package noder

import (
	"internal/pkgbits"
	"maps"
	"strings"

	"cmd/compile/internal/base"
	"cmd/compile/internal/inline"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/midway"
	"cmd/compile/internal/pgoir"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/internal/goobj"
)

// This file implements the noder's part of a merged compile, which
// compiles all packages of a program in one process.
//
// Its input are the unified IR stubs of the packages (see writePkgStub).
// References between stubs are resolved by objReader, so a merged compile
// reads no export data: an imported object is the object that the compile
// of its package has already built.

// merged reports whether this is a merged compile.
func merged() bool { return base.Flag.IPOMerge != "" }

// restricted reports whether this is a merged compile that must do the same
// as an ordinary compile. It then can't use what an ordinary compile of the
// local package doesn't know.
func restricted() bool { return merged() && base.Flag.FileTable != "" }

// Prepare sets up the optimizations that use all packages of the program.
func Prepare(stubs []*Stub) {
	if restricted() || base.Debug.IPOSingle == 0 && base.Debug.IPOFew == 0 {
		return
	}
	count, loops := countCallSites(stubs)
	inline.CallSites = func(fn *ir.Func) (n int, loop bool) {
		sym := fn.Sym()
		if sym == nil || fn.OClosure != nil {
			return 0, false
		}
		name := sym.Name
		if strings.Contains(name, "[") {
			if base.Debug.IPOGeneric == 0 {
				return 0, false
			}
			name = withoutTypeArgs(name)
		}
		name = sym.Pkg.Path + "." + name
		return count[name], loops[name]
	}
}

// visibleBodies has the functions of other packages whose bodies the
// export data of the package's direct imports would hold.
var visibleBodies map[*types.Sym]bool

// visibleDecls has the objects that the export data of the package's
// direct imports would hold.
var visibleDecls map[*types.Sym]bool

// visible reports whether an ordinary compile of the local package would
// know the object sym.
func visible(sym *types.Sym) bool {
	return !restricted() || sym.Pkg == types.LocalPkg || visibleDecls[sym]
}

// expandedInlines lists the functions whose Inl.Dcl was set while
// compiling the package.
var expandedInlines []*ir.Func

var stubs = make(map[string]*Stub)

// Load makes s the package that is being compiled. It is the merged
// compile's counterpart of LoadPackage. The packages that s imports must
// have been compiled before.
func (s *Stub) Load() {
	inline.InlineCall = unifiedInlineCall
	typecheck.HaveInlineBody = unifiedHaveInlineBody
	pgoir.LookupFunc = LookupFunc
	pgoir.PostLookupCleanup = PostLookupCleanup

	renameinitgen = 0
	midwayOriginals = nil
	bridgePkgReader = nil
	simdPkgReader = nil

	visibleBodies = make(map[*types.Sym]bool)
	visibleDecls = make(map[*types.Sym]bool)
	for _, path := range s.Imports {
		if path == midway.SimdPkg {
			base.Fatalf("merged compile does not support package %s", path)
		}
		pkg := types.UnsafePkg
		if path != "unsafe" {
			pkg = types.NewPkg(path, "")
			imp := stubs[path]
			if imp == nil {
				base.Fatalf("package %s is compiled before its import %s", s.PkgPath, path)
			}
			maps.Copy(visibleBodies, imp.bodies)
			maps.Copy(visibleDecls, imp.decls)
		}
		pkg.Direct = true
		typecheck.Target.Imports = append(typecheck.Target.Imports, pkg)
	}
	for _, path := range s.LinkImports {
		// All packages are compiled together, there is no need to
		// check that they fit together.
		base.Ctxt.AddImport(path, goobj.FingerprintType{})
	}

	loadLocalStub(s.pr)
	stubs[s.PkgPath] = s
}

// NoteExports records what an importer can use of the local package. It
// must run when an ordinary compile would write its export data.
func (s *Stub) NoteExports() {
	if !restricted() {
		return
	}
	s.decls, s.bodies = exported()
}

// makeImported lets importers of the package see fn as an imported function.
func makeImported(fn *ir.Func) {
	if fn.Nname.Func != fn {
		return // already done
	}
	fn.Nname.Func = fn.Imported()
	fn.Nname.Defn = nil
	fn.Nname.Opt = nil
}

// Finish turns the local package into an imported one. The functions that the
// package compiles stay as they are.
func (s *Stub) Finish() {
	for fn, pri := range bodyReader {
		if fn.OClosure != nil || ir.IsBlank(fn.Nname) {
			continue
		}
		importBodyReader[fn.Sym()] = pri
		makeImported(fn)
	}
	clear(bodyReader)
	for _, fn := range typecheck.Target.Funcs {
		if fn.OClosure == nil {
			makeImported(fn)
		}
	}

	for _, n := range typecheck.Target.Externs {
		if n.Op() == ir.ONAME {
			n.Defn = nil
		}
	}
	for _, fn := range expandedInlines {
		if fn.Nname.Func == fn {
			fn.Nname.Func = fn.WithoutInlDcl()
		}
	}
	expandedInlines = nil

	// Each package that needs a wrapper defines it, as dupok.
	for _, sym := range wrapperSyms {
		sym.SetSiggen(false)
		sym.SetUniq(false)
		sym.Def = nil
	}
	wrapperSyms = nil

	// The same goes for dictionaries. The backend evaluates loads from a
	// dictionary if the package defines it.
	for _, sym := range dictSyms {
		sym.Def = nil
	}
	dictSyms = nil
}

// readForExport reads the declaration of an imported object that the package
// didn't use, so that comparable compiles export the same bodies. It
// returns nil if the object is generic.
func readForExport(pr *pkgReader, idx index) *ir.Name {
	n, err := pr.objIdxMayFail(idx, nil, nil, false)
	if err != nil {
		return nil
	}
	obj, _ := n.(*ir.Name)
	return obj
}

// exported returns the objects, and the functions whose bodies, the export
// data of the local package would hold. It follows linker.relocIdx.
func exported() (decls, bodies map[*types.Sym]bool) {
	type elem struct {
		pr  *pkgReader
		idx index // absolute
	}
	seen := make(map[elem]bool)
	decls = make(map[*types.Sym]bool)
	bodies = make(map[*types.Sym]bool)

	var visit func(pr *pkgReader, k pkgbits.SectionKind, idx index)
	var visitObj func(pr *pkgReader, idx index)

	visitRelocs := func(pr *pkgReader, k pkgbits.SectionKind, idx index) {
		r := pr.NewDecoderRaw(k, idx)
		for _, rent := range r.Relocs {
			visit(pr, rent.Kind, rent.Idx)
		}
	}
	visit = func(pr *pkgReader, k pkgbits.SectionKind, idx index) {
		e := elem{pr, index(pr.AbsIdx(k, idx))}
		if seen[e] {
			return
		}
		seen[e] = true
		switch k {
		case pkgbits.SectionString, pkgbits.SectionPkg:
		case pkgbits.SectionObj:
			visitObj(pr, idx)
		default:
			visitRelocs(pr, k, idx)
		}
	}
	visitBody := func(obj *ir.Name) {
		fn := obj.Func
		if fn.Inl == nil || bodies[obj.Sym()] {
			return
		}
		pri, ok := bodyReaderFor(fn)
		if !ok {
			return
		}
		bodies[obj.Sym()] = true
		visit(pri.pr, pkgbits.SectionBody, pri.idx)
	}
	visitObj = func(pr *pkgReader, idx index) {
		path, name, tag := pr.PeekObj(idx)
		sym := types.NewPkg(path, "").Lookup(name)
		if decls[sym] {
			return
		}
		decls[sym] = true
		if tag == pkgbits.ObjStub {
			pri, ok := objReader[sym]
			if !ok {
				return // builtin or unsafe
			}
			pr, idx = pri.pr, pri.idx
		}

		visitRelocs(pr, pkgbits.SectionObj, idx)
		visitRelocs(pr, pkgbits.SectionName, idx)
		visitRelocs(pr, pkgbits.SectionObjDict, idx)

		// The extension data refers to the function's body, or the bodies
		// of a type's methods. Export data keeps that for generic objects
		// only, which have no definition.
		obj, _ := sym.Def.(*ir.Name)
		if obj == nil {
			obj = readForExport(pr, idx)
		}
		if obj == nil {
			visitRelocs(pr, pkgbits.SectionObjExt, idx)
			return
		}
		if obj.Op() == ir.ONAME && obj.Class == ir.PFUNC {
			visitBody(obj)
		}
		if obj.Op() == ir.OTYPE && !obj.Alias() {
			if typ := obj.Type(); !typ.IsInterface() {
				for _, method := range typ.Methods() {
					visitBody(method.Nname.(*ir.Name))
				}
			}
		}
	}

	r := localPkgReader.NewDecoder(pkgbits.SectionMeta, pkgbits.PublicRootIdx, pkgbits.SyncPublic)
	r.Sync(pkgbits.SyncPkg)
	r.Reloc(pkgbits.SectionPkg)
	if r.Version().Has(pkgbits.HasInit) {
		r.Bool()
	}
	for i, n := 0, r.Len(); i < n; i++ {
		r.Sync(pkgbits.SyncObject)
		if r.Version().Has(pkgbits.DerivedFuncInstance) {
			assert(!r.Bool())
		}
		idx := r.Reloc(pkgbits.SectionObj)
		assert(r.Len() == 0)
		if _, name, _ := localPkgReader.PeekObj(idx); types.IsExported(name) {
			visit(localPkgReader, pkgbits.SectionObj, idx)
		}
	}
	return decls, bodies
}
