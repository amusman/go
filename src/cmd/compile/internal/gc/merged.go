// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc

import (
	"log"
	"os"
	"slices"
	"strings"

	"cmd/compile/internal/base"
	"cmd/compile/internal/dwarfgen"
	"cmd/compile/internal/escape"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/noder"
	"cmd/compile/internal/ssagen"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/internal/obj"
	"cmd/internal/objabi"
)

// fileTable has the file names in base.Flag.FileTable.
var fileTable []string

// mergedStub is the package that a merged compile is compiling.
var mergedStub *noder.Stub

// mergedSymIdx has the symbol indexes of the packages written so far.
var mergedSymIdx = make(obj.SymIdxTable)

// A pendingPkg is a package whose functions are being compiled while the
// frontend works on other packages.
type pendingPkg struct {
	compile *pkgCompile
	nodes   int // size of the functions
	stub    *noder.Stub

	finished bool // stub.Finish was called
	imported bool // the declarations look like imported ones for good

	// What the frontend needs to go on with the package.
	ctxt  *obj.Link
	vars  base.PkgVars
	flags pkgFlags
}

// ssaDebugFlag is whether there is a -d=ssa/... flag.
var ssaDebugFlag bool

// backendPrintsPos reports whether there is a debugging flag that lets the code
// generator print positions. It uses base.Ctxt for that, so the frontend must
// not work on another package.
func backendPrintsPos() bool {
	return ssaDebugFlag || base.Flag.LowerM != 0 || base.Debug.Append != 0 || base.Debug.Defer != 0 ||
		base.Debug.Nil != 0 || base.Debug.TypeAssert != 0 || base.Debug.MergeLocalsTrace != 0
}

// maxPendingNodes limits the memory that pending packages need. A fixed limit
// makes the order in which the frontend does things independent of timing.
const maxPendingNodes = 500_000

// compileMerged compiles all packages listed in -ipomerge. Each line of
// that file has the names of an archive with a stub and of the object file
// to write for it. Imported packages come first.
//
// The packages share types and declarations. Everything that ends up in an
// object file belongs to one package: its linker symbols, inlining tree,
// and counters used in symbol names. See [ir.Package] and [base.PerPackage].
//
// While the code generator compiles the functions of a package, the frontend
// starts with the next ones. When there is enough work for the code
// generator, it finishes the oldest package.
func compileMerged() {
	type job struct {
		stub *noder.Stub
		out  string
	}
	var jobs []job
	for _, line := range readLines(base.Flag.IPOMerge) {
		stub, out, ok := strings.Cut(line, " ")
		if !ok {
			log.Fatalf("%s: malformed line %q", base.Flag.IPOMerge, line)
		}
		jobs = append(jobs, job{noder.ReadStub(stub), out})
	}

	stubs := make([]*noder.Stub, len(jobs))
	for i, j := range jobs {
		stubs[i] = j.stub
	}
	noder.Prepare(stubs)

	var pkgs, pending []*pendingPkg
	pendingNodes := 0
	finishOldest := func() {
		p := pending[0]
		pending = pending[1:]
		pendingNodes -= p.nodes
		p.finish()
	}

	// Comparing with separate compiles needs one package at a time, since the
	// export data has what is known after the package was compiled.
	overlap := base.Flag.LowerC > 1 && base.Flag.FileTable == "" && !backendPrintsPos()

	flags := currentFlags()
	for _, j := range jobs {
		s := j.stub

		f := flags
		f.Std = s.Std
		f.Complete = s.Complete
		f.CompilingRuntime = s.CompilingRuntime
		if s.CompilingRuntime { // see base.ParseFlags
			f.N = 0
			f.Optimize = true
			f.Checkptr = 0
			f.Libfuzzer = 0
		}
		if objabi.LookupPkgSpecial(s.PkgPath).NoInstrument {
			f.Race = false
			f.MSan = false
			f.ASan = false
		}
		f.Instrumenting = f.Race || f.MSan || f.ASan
		f.Lang = s.Lang
		f.BuildID = s.BuildID
		f.LinkObj = j.out
		f.EmbedPatterns = s.EmbedPatterns
		f.EmbedFiles = s.EmbedFiles

		pkgs = append(pkgs, &pendingPkg{stub: s, flags: f})
	}

	// add starts generating code for p.
	add := func(p *pendingPkg) {
		p.compile.frontend2()
		if overlap {
			p.compile.beforeBatch = p.setImported
		}
		if !p.compile.advance() && overlap {
			p.setImported()
		}
		base.ExitIfErrors()
		p.vars = base.SavePkgVars()
		for _, fn := range typecheck.Target.Funcs {
			p.nodes += int(fn.NumPreWalkNodes)
		}
		pending = append(pending, p)
		pendingNodes += p.nodes
		for len(pending) > 0 && (!overlap || pendingNodes > maxPendingNodes) {
			finishOldest()
		}
	}
	// The code generator reads some flags too.
	drainFor := func(p *pendingPkg) {
		if p.flags.codegenFlags != currentFlags().codegenFlags {
			for len(pending) > 0 {
				finishOldest()
			}
		}
	}

	if base.Flag.FileTable != "" || base.Debug.IPOEscape == 0 {
		for _, p := range pkgs {
			drainFor(p)
			p.load()
			p.compile.escapes()
			add(p)
		}
	} else {
		for _, p := range pkgs {
			p.load()
			base.ExitIfErrors()
			p.stub.Finish()
			p.finished = true
			p.vars = base.SavePkgVars()
		}
		escapeProgram(pkgs)
		for _, p := range pkgs {
			drainFor(p)
			p.enter()
			p.stub.SetLocal(true)
			add(p)
		}
	}
	for len(pending) > 0 {
		finishOldest()
	}
}

// load reads the package and runs the frontend up to escape analysis.
func (p *pendingPkg) load() {
	s := p.stub
	mergedStub = s
	p.flags.set()
	resetForPackage(s.PkgPath)
	p.ctxt = base.Ctxt
	types.ParseLangFlag()

	symABIs := ssagen.NewSymABIs()
	if s.SymABIs != "" {
		symABIs.ParseSymABIs(s.PkgPath+" symabis", s.SymABIs)
	}
	s.Load()

	p.compile = &pkgCompile{symABIs: symABIs}
	p.compile.frontend()
}

// enter makes p the package that the frontend is working on.
func (p *pendingPkg) enter() {
	base.Ctxt = p.ctxt
	base.Flag.LowerP = &p.ctxt.Pkgpath
	p.vars.Restore()
	p.flags.set()
}

// setImported lets the declarations of p look like those of an imported
// package.
func (p *pendingPkg) setImported() {
	if !p.finished {
		p.stub.Finish()
		p.finished = true
	} else {
		p.stub.SetLocal(false)
	}
	p.imported = true
}

// escapeProgram does the escape analysis of all packages together.
func escapeProgram(pkgs []*pendingPkg) {
	var cur *pendingPkg
	prog := escape.NewProgram(func(i int) {
		if cur != nil {
			cur.vars = base.SavePkgVars()
		}
		cur = pkgs[i]
		cur.enter()
		cur.stub.SetLocalShared()
	})
	for _, p := range pkgs {
		p.stub.SetLocal(true)
	}
	noder.FindShared(noderStubs(pkgs))
	for _, p := range pkgs {
		p.enter()
		prog.AddPackage(typecheck.Target.Funcs, typecheck.Target.MethodTypes)
		p.vars = base.SavePkgVars()
	}
	prog.Run()
	cur.vars = base.SavePkgVars()
	for _, p := range pkgs {
		p.stub.SetLocal(false)
	}
}

func noderStubs(pkgs []*pendingPkg) []*noder.Stub {
	stubs := make([]*noder.Stub, len(pkgs))
	for i, p := range pkgs {
		stubs[i] = p.stub
	}
	return stubs
}

// finish waits until the functions of p are compiled and writes its object
// file.
func (p *pendingPkg) finish() {
	c := p.compile
	c.wait()

	p.enter()
	for c.advance() {
		c.wait()
	}
	c.write()
	base.ExitIfErrors()
	if !p.imported {
		p.setImported()
	}
	p.stub.Release()

	// Other packages can still refer to the functions, for example from an
	// ir.Name in an inlined body. Release what they hold.
	for _, fn := range typecheck.Target.Funcs {
		*fn = ir.Func{}
	}
	*typecheck.Target = ir.Package{}
	*p = pendingPkg{}
	releaseWritten()
	written = append(written, base.Ctxt)
}

// pkgFlags has the flags that differ between packages.
type pkgFlags struct {
	Std, Complete          bool
	Lang, BuildID, LinkObj string
	EmbedPatterns          map[string][]string
	EmbedFiles             map[string]string
	codegenFlags
}

// codegenFlags has those that the code generator uses.
type codegenFlags struct {
	N                   base.CountFlag
	Optimize            bool
	CompilingRuntime    bool
	Race, MSan, ASan    bool
	Instrumenting       bool
	Checkptr, Libfuzzer int
}

func currentFlags() pkgFlags {
	return pkgFlags{
		Std:      base.Flag.Std,
		Complete: base.Flag.Complete,
		Lang:     base.Flag.Lang,
		BuildID:  base.Flag.BuildID,
		LinkObj:  base.Flag.LinkObj,
		codegenFlags: codegenFlags{
			N:                base.Flag.N,
			Optimize:         base.Ctxt.Flag_optimize,
			CompilingRuntime: base.Flag.CompilingRuntime,
			Race:             base.Flag.Race,
			MSan:             base.Flag.MSan,
			ASan:             base.Flag.ASan,
			Instrumenting:    base.Flag.Cfg.Instrumenting,
			Checkptr:         base.Debug.Checkptr,
			Libfuzzer:        base.Debug.Libfuzzer,
		},
	}
}

func (f *pkgFlags) set() {
	base.Flag.Std = f.Std
	base.Flag.Complete = f.Complete
	base.Flag.Lang = f.Lang
	base.Flag.BuildID = f.BuildID
	base.Flag.LinkObj = f.LinkObj
	base.Flag.Cfg.Embed.Patterns = f.EmbedPatterns
	base.Flag.Cfg.Embed.Files = f.EmbedFiles
	if f.codegenFlags == currentFlags().codegenFlags {
		return // the code generator may be running
	}
	base.Flag.N = f.N
	base.Ctxt.Flag_optimize = f.Optimize
	base.Flag.CompilingRuntime = f.CompilingRuntime
	base.Flag.Race = f.Race
	base.Flag.MSan = f.MSan
	base.Flag.ASan = f.ASan
	base.Flag.Cfg.Instrumenting = f.Instrumenting
	base.Debug.Checkptr = f.Checkptr
	base.Debug.Libfuzzer = f.Libfuzzer
}

// written has the contexts of the packages that were written. The last one can
// still be base.Ctxt, which is needed to make the next one.
var written []*obj.Link

// releaseWritten releases what the contexts in written hold.
func releaseWritten() {
	for _, c := range written {
		if c != base.Ctxt {
			*c = obj.Link{}
		}
	}
	written = slices.DeleteFunc(written, func(c *obj.Link) bool { return c != base.Ctxt })
}

// resetForPackage resets the state that belongs to one package.
func resetForPackage(path string) {
	old := base.Ctxt
	ctxt := obj.Linknew(ssagen.Arch.LinkArch)
	ctxt.CompressInstructions = old.CompressInstructions
	ctxt.Debugasm = old.Debugasm
	ctxt.Debugvlog = old.Debugvlog
	ctxt.Debugpcln = old.Debugpcln
	ctxt.Flag_shared = old.Flag_shared
	ctxt.Flag_dynlink = old.Flag_dynlink
	ctxt.Flag_linkshared = old.Flag_linkshared
	ctxt.Flag_optimize = old.Flag_optimize
	ctxt.Flag_locationlists = old.Flag_locationlists
	ctxt.Flag_noRefName = old.Flag_noRefName
	ctxt.Flag_maymorestack = old.Flag_maymorestack
	ctxt.Retpoline = old.Retpoline
	ctxt.Bso = old.Bso
	ctxt.Pathname = old.Pathname
	ctxt.DiagFunc = old.DiagFunc
	ctxt.DiagFlush = old.DiagFlush
	ctxt.UseBASEntries = old.UseBASEntries
	// Positions are part of the shared declarations. An object file lists
	// the files that the package uses.
	ctxt.PosTable = old.PosTable.Share()
	if base.Flag.FileTable != "" {
		ctxt.PosTable.Preload(fileTable)
		ctxt.DwTextCount = objabi.DummyDwarfFunctionCountForAssembler()
	} else {
		ctxt.PosTable.XPos(old.PosTable.Pos(base.AutogeneratedPos))
	}
	ctxt.Pkgpath = path
	ctxt.Std = base.Flag.Std
	if base.Flag.Dwarf {
		ctxt.DwFixups = obj.NewDwarfFixupTable(ctxt)
	}
	base.Ctxt = ctxt
	base.Flag.LowerP = &ctxt.Pkgpath
	ssagen.Arch.LinkArch.Init(ctxt)

	releaseWritten()

	base.ResetPkgVars()
	for _, pkg := range types.PkgMap() {
		pkg.Direct = false
	}
	types.LocalPkg = types.NewPkg(path, "")
	typecheck.Target = newPackage()

	recordFlags()

}

// readLines returns the lines of a file.
func readLines(file string) []string {
	b, err := os.ReadFile(file)
	if err != nil {
		log.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// recordedLowerL is the value of -l on the command line.
var recordedLowerL base.CountFlag

// recordFlags records flags that affect the build result. (And doesn't
// record flags that don't, since that would cause spurious changes in the
// binary.)
func recordFlags() {
	lowerL := base.Flag.LowerL
	base.Flag.LowerL = recordedLowerL
	dwarfgen.RecordFlags("B", "N", "l", "msan", "race", "asan", "shared", "dynlink", "dwarf", "dwarflocationlists", "dwarfbasentries", "smallframes", "spectre")
	base.Flag.LowerL = lowerL
}
