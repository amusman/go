// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package noder

import (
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

	for _, path := range s.Imports {
		if path == midway.SimdPkg {
			base.Fatalf("merged compile does not support package %s", path)
		}
		pkg := types.UnsafePkg
		if path != "unsafe" {
			pkg = types.NewPkg(path, "")
			if stubs[path] == nil {
				base.Fatalf("package %s is compiled before its import %s", s.PkgPath, path)
			}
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

// Finish turns the local package into an imported one.
func (s *Stub) Finish() {
	for fn, pri := range bodyReader {
		if fn.OClosure != nil || ir.IsBlank(fn.Nname) {
			continue
		}
		importBodyReader[fn.Sym()] = pri
		fn.ResetToImported()
	}
	clear(bodyReader)
	for _, fn := range typecheck.Target.Funcs {
		if fn.OClosure == nil {
			fn.ResetToImported()
		}
	}

	for _, n := range typecheck.Target.Externs {
		if n.Op() == ir.ONAME {
			n.Defn = nil
		}
	}
	for _, fn := range expandedInlines {
		fn.Inl.Dcl = nil
		fn.Inl.HaveDcl = false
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
