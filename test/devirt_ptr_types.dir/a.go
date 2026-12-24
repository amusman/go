// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package a

type I interface{ M() }

type t struct{ n int }

var t1, t2 = &t{1}, &t{2}

//go:noinline
func (t *t) M() { // ERROR "t does not escape"
	println(t.n)
}

func New1() I { // ERROR "can inline New1"
	return t1
}

func New2() I { // ERROR "can inline New2"
	return t2
}
