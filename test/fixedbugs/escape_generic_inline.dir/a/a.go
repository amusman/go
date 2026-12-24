// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package a

//go:noinline
func look[T any](p *int, t T) int { return *p }

func Direct(p *int) int { return look(p, 1) }

// The instantiation of look for string is only in the body of nested.

//go:noinline
func nested[T any](p *int, t T) int { return look(p, "x") + 1 }

func Nested(p *int) int { return nested(p, 1) }

type S[T any] struct{ t T }

//go:noinline
func (s *S[T]) look(p *int) int { return *p }

func Method(p *int) int {
	s := S[int]{1}
	return s.look(p)
}

//go:noinline
func call[T any](p *int, t T) int {
	f := func() int { return look(p, t) }
	return apply(f) + f()
}

//go:noinline
func apply(f func() int) int { return f() }

func Closure(p *int) int { return call(p, 1) }

// The call of nested is only visible after inlining in a closure.

//go:noinline
func callNested[T any](p *int, t T) int {
	return apply(func() int { return Nested2(p) })
}

func Nested2(p *int) int { return nested(p, 2.5) }

func ClosureNested(p *int) int { return callNested(p, 1) }

// The argument does escape here.

var Sink *int

//go:noinline
func leak[T any](p *int, t T) int { Sink = p; return *p }

func Leak(p *int) int { return leak(p, 1) }
