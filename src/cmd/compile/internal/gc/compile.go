// Copyright 2011 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gc

import (
	"cmp"
	"internal/race"
	"math/rand"
	"slices"
	"sync"

	"cmd/compile/internal/base"
	"cmd/compile/internal/inline"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/liveness"
	"cmd/compile/internal/loopvar"
	"cmd/compile/internal/objw"
	"cmd/compile/internal/pgoir"
	"cmd/compile/internal/ssacompile"
	"cmd/compile/internal/ssagen"
	"cmd/compile/internal/staticinit"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/compile/internal/walk"
	"cmd/internal/obj"
)

// "Portable" code generation.

// A pkgCompile compiles the package typecheck.Target.
type pkgCompile struct {
	symABIs *ssagen.SymABIs
	profile *pgoir.Profile

	transformed []loopvar.VarAndLoop

	nextFunc, nextExtern int        // progress in typecheck.Target
	queue                []*ir.Func // functions waiting to be compiled
	running              *batch     // functions being compiled, or nil

	beforeBatch func() // if not nil, called before the first batch
}

func (c *pkgCompile) enqueueFunc(fn *ir.Func) {
	fn.Target = typecheck.Target
	if ir.FuncName(fn) == "_" {
		// Skip compiling blank functions.
		// Frontend already reported any spec-mandated errors (#29870).
		return
	}

	if fn.IsClosure() {
		return // we'll get this as part of its enclosing function
	}

	if ssagen.CreateWasmImportWrapper(fn) {
		return
	}

	if len(fn.Body) == 0 {
		if needsIntrinsicBody(fn, c.symABIs) {
			// Generate the function body for a bodyless intrinsic, in case it
			// is used in a non-call context (e.g. as a function pointer).
			// We skip functions defined in assembly, or has a linkname (which
			// could be defined in another package).
			ssagen.GenIntrinsicBody(fn)
		} else {
			// Initialize ABI wrappers if necessary.
			ir.InitLSym(fn, false)
			types.CalcSize(fn.Type())
			a := ssagen.AbiForBodylessFuncStackMap(fn)
			abiInfo := a.ABIAnalyzeFuncType(fn.Type()) // abiInfo has spill/home locations for wrapper
			if fn.ABI == obj.ABI0 {
				// The current args_stackmap generation assumes the function
				// is ABI0, and only ABI0 assembly function can have a FUNCDATA
				// reference to args_stackmap (see cmd/internal/obj/plist.go:Flushplist).
				// So avoid introducing an args_stackmap if the func is not ABI0.
				liveness.WriteFuncMap(fn, abiInfo)

				x := ssagen.EmitArgInfo(fn, abiInfo)
				objw.Global(x, int32(len(x.P)), obj.RODATA|obj.LOCAL)
			}
			return
		}
	}

	errorsBefore := base.Errors()

	todo := []*ir.Func{fn}
	for len(todo) > 0 {
		next := todo[len(todo)-1]
		todo = todo[:len(todo)-1]

		c.prepareFunc(next)
		todo = append(todo, next.Closures...)
	}

	if base.Errors() > errorsBefore {
		return
	}

	// Enqueue just fn itself. startBatch will handle
	// scheduling compilation of its closures after it's done.
	c.queue = append(c.queue, fn)
}

func needsIntrinsicBody(fn *ir.Func, symABIs *ssagen.SymABIs) bool {
	return len(fn.Body) == 0 && ir.IsIntrinsicSym(fn.Sym()) && fn.Sym().Linkname == "" && !symABIs.HasDef(fn.Sym())
}

// prepareFunc handles any remaining frontend compilation tasks that
// aren't yet safe to perform concurrently.
func (c *pkgCompile) prepareFunc(fn *ir.Func) {
	fn.Target = typecheck.Target
	fn.SetPgoHot(inline.IsPgoHotFunc(fn, c.profile) || inline.HasPgoHotInline(fn))

	// Set up the function's LSym early to avoid data races with the assemblers.
	// Do this before walk, as walk needs the LSym to set attributes/relocations
	// (e.g. in MarkTypeUsedInInterface).
	ir.InitLSym(fn, true)

	// If this function is a compiler-generated outlined global map
	// initializer function, register its LSym for later processing.
	if staticinit.MapInitToVar != nil {
		if _, ok := staticinit.MapInitToVar[fn]; ok {
			ssagen.RegisterMapInitLsym(fn.Linksym())
		}
	}

	// Calculate parameter offsets.
	types.CalcSize(fn.Type())

	// Generate wrappers between Go ABI and Wasm ABI, for a wasmexport
	// function.
	// Must be done after InitLSym and CalcSize.
	ssagen.GenWasmExportWrapper(fn)

	walk.Walk(fn)
	if ir.MatchAstDump(fn, "walk") {
		ir.AstDump(fn, "walk, "+ir.FuncName(fn))
	}

	base.Ctxt.DwTextCount++
}

// A batch is a list of functions of one package to generate code for.
type batch struct {
	ctxt    *obj.Link
	queue   []*ir.Func // the next function is the last one
	running int        // functions that workers are compiling
	done    chan bool  // closed when all functions are compiled
}

// backend has the workers that generate code.
var backend struct {
	mu      sync.Mutex
	work    sync.Cond
	started bool
	batches []*batch // the batches with functions in their queue, oldest first
}

// startBatch lets the workers compile the functions in c.queue.
func (c *pkgCompile) startBatch() {
	if c.beforeBatch != nil {
		c.beforeBatch()
		c.beforeBatch = nil
	}

	queue := c.queue
	c.queue = nil
	if race.Enabled {
		// Randomize compilation order to try to shake out races.
		tmp := make([]*ir.Func, len(queue))
		perm := rand.Perm(len(queue))
		for i, v := range perm {
			tmp[v] = queue[i]
		}
		copy(queue, tmp)
	} else {
		// Compile the longest functions first,
		// since they're most likely to be the slowest.
		// This helps avoid stragglers.
		// Since we remove from the end of the slice queue,
		// that means shortest to longest.
		slices.SortFunc(queue, func(a, b *ir.Func) int {
			return cmp.Compare(a.NumPreWalkNodes, b.NumPreWalkNodes)
		})
	}

	b := &batch{ctxt: base.Ctxt, queue: queue, done: make(chan bool)}
	b.ctxt.InParallel = true
	c.running = b
	if base.Flag.IPOMerge == "" {
		types.CalcSizeDisabled = true // not safe to calculate sizes concurrently
	}

	backend.mu.Lock()
	defer backend.mu.Unlock()
	if !backend.started {
		backend.started = true
		backend.work.L = &backend.mu
		for id := range base.Flag.LowerC {
			go backendWorker(id)
		}
	}
	backend.batches = append(backend.batches, b)
	backend.work.Broadcast()
}

// wait waits until the batch started last is compiled.
func (c *pkgCompile) wait() {
	if c.running == nil {
		return
	}
	<-c.running.done
	c.running.ctxt.InParallel = false
	c.running = nil
	types.CalcSizeDisabled = false

	ssacompile.PostCompile()
}

func backendWorker(id int) {
	backend.mu.Lock()
	for {
		for len(backend.batches) == 0 {
			backend.work.Wait()
		}
		// Older batches come first. The frontend waits for them.
		b := backend.batches[0]
		fn := b.queue[len(b.queue)-1]
		b.queue = b.queue[:len(b.queue)-1]
		if len(b.queue) == 0 {
			backend.batches = slices.Delete(backend.batches, 0, 1)
		}
		b.running++
		backend.mu.Unlock()

		ssagen.Compile(ssacompile.Compiler{}, fn, id)
		closures := fn.Closures

		// Free IR data that is no longer needed once machine code has been generated.
		fn.Body = nil
		fn.Dcl = nil
		fn.ClosureVars = nil
		// We need to retain debug info for inlined functions because it is used to build
		// DWARF for the functions that this function was inlined into.
		if !fn.LSym.WasInlined() {
			fn.DebugInfo = nil
		}

		backend.mu.Lock()
		b.running--
		if len(closures) != 0 {
			if len(b.queue) == 0 {
				backend.batches = slices.Insert(backend.batches, 0, b)
			}
			b.queue = append(b.queue, closures...)
			backend.work.Broadcast()
		}
		if len(b.queue) == 0 && b.running == 0 {
			close(b.done)
		}
	}
}
