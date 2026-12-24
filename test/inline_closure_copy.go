// run

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Test that calls in a closure are inlined after inlining copied the
// closure into another function.

package main

import (
	"fmt"
	"testing"
)

type T struct{ x int }

// The object is on the stack only if newT is inlined.
func newT(x int) *T { return &T{x} }

func one(x int) func() int {
	return func() int { return newT(x).x }
}

// Inlining two copies a closure, and inlining one into that copies another.
func two(x int) func() int {
	return func() int { return one(x)() + newT(x).x }
}

// Inlining must terminate.
func recursive(n int) func() int {
	return func() int {
		if n == 0 {
			return 0
		}
		return 1 + recursive(n-1)()
	}
}

func even(n int) func() bool {
	return func() bool { return n == 0 || odd(n-1)() }
}

func odd(n int) func() bool {
	return func() bool { return n != 0 && even(n-1)() }
}

//go:noinline
func call[R any](f func() R) R { return f() }

func check(name string, f func() int, want int) {
	if got := f(); got != want {
		panic(fmt.Sprintf("%s: got %d, want %d", name, got, want))
	}
	if n := testing.AllocsPerRun(100, func() { f() }); n != 0 {
		panic(fmt.Sprintf("%s: got %v allocations, want 0", name, n))
	}
}

func main() {
	check("one", one(1000), 1000)
	check("two", two(1000), 2000)
	if got := call(recursive(20)); got != 20 {
		panic(got)
	}
	if !call(even(20)) || call(odd(20)) {
		panic("even or odd is wrong")
	}
}
