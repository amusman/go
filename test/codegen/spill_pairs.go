// asmcheck

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package codegen

// Check that spills and restores are next to each other, both in the code
// and on the stack, so that they can use paired instructions.

//go:noinline
func spillAll() {
}

//go:noinline
func spillString() string {
	return "x"
}

//go:noinline
func spillFloats() (float64, float64) {
	return 1, 2
}

//go:noinline
func spillInts() (a, b int, c, d int32) {
	return
}

//go:noinline
func spillUse(a, b, c, d int) {
}

func spillInt(p *int) int {
	a, b, _, _ := spillInts() // arm64:`STP \(R[0-9]+, R[0-9]+\), .*\(SP\)` -`MOVD R[0-9]+, .*\(SP\)`
	spillAll()
	return a * b // arm64:`LDP .*\(SP\), \(R[0-9]+, R[0-9]+\)` -`MOVD .*\(SP\), R[0-9]+`
}

func spillInt32() int32 {
	_, _, c, d := spillInts() // arm64:`STPW \(R[0-9]+, R[0-9]+\), .*\(SP\)`
	spillAll()
	return c * d // arm64:`LDPSW .*\(SP\), \(R[0-9]+, R[0-9]+\)`
}

func spillFloat() float64 {
	a, b := spillFloats() // arm64:`FSTPD \(F[0-9]+, F[0-9]+\), .*\(SP\)`
	spillAll()
	return a * b // arm64:`FLDPD .*\(SP\), \(F[0-9]+, F[0-9]+\)`
}

// One slot has a pointer, the other one doesn't.
func spillPtrLen() string {
	s := spillString() // arm64:`STP \(R[0-9]+, R[0-9]+\), .*\(SP\)`
	spillAll()
	return s // arm64:`LDP .*\(SP\), \(R[0-9]+, R[0-9]+\)`
}

// Slots a and c can't be next to all others, but any 2 pairs will do.
func spillFour() {
	a, b, _, _ := spillInts() // arm64:`STP \(R[0-9]+, R[0-9]+\), .*\(SP\)`
	c, d, _, _ := spillInts() // arm64:`STP \(R[0-9]+, R[0-9]+\), .*\(SP\)`
	spillAll()
	spillUse(a, b, c, d) // arm64:`LDP .*\(SP\), \(R[0-9]+, R[0-9]+\)` -`MOVD .*\(SP\), R[0-9]+`
	spillAll()
	spillUse(d, c, b, a) // arm64:`LDP .*\(SP\), \(R[0-9]+, R[0-9]+\)` -`MOVD .*\(SP\), R[0-9]+`
}

// Restores come just before their uses, so they have to move.
func spillMove(x int) int {
	a, b, _, _ := spillInts() // arm64:`STP \(R[0-9]+, R[0-9]+\), .*\(SP\)`
	spillAll()
	x = a * 5 // arm64:`LDP .*\(SP\), \(R[0-9]+, R[0-9]+\)`
	x ^= x >> 3
	return x + b // arm64:-`MOVD .*\(SP\), R[0-9]+`
}
