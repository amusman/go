// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"fmt"
	"testing"

	"escape_generic_inline.dir/a"
)

func main() {
	check("Direct", 0, 1, func() int { x := 1; return a.Direct(&x) })
	check("Nested", 0, 2, func() int { x := 1; return a.Nested(&x) })
	check("Method", 0, 1, func() int { x := 1; return a.Method(&x) })
	check("Closure", 0, 2, func() int { x := 1; return a.Closure(&x) })
	check("ClosureNested", 0, 2, func() int { x := 1; return a.ClosureNested(&x) })
	check("Leak", 1, 1, func() int { x := 1; return a.Leak(&x) })
	if *a.Sink != 1 {
		panic("wrong value for Sink")
	}
}

func check(name string, allocs float64, want int, f func() int) {
	if got := f(); got != want {
		panic(fmt.Sprintf("%s: got %d, want %d", name, got, want))
	}
	if n := testing.AllocsPerRun(100, func() { f() }); n != allocs {
		panic(fmt.Sprintf("%s: got %v allocations, want %v", name, n, allocs))
	}
}
