// run -gcflags=-d=sink=1

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Allocations move into the branch that uses them, but the evaluation of
// their operands doesn't.

package main

import (
	"fmt"
	"os"
	"testing"
)

type page struct{ id, flags int }

func assert(c bool, msg string, v ...any) {
	if !c {
		panic(fmt.Sprintf(msg, v...))
	}
}

var verbose = len(os.Args) > 5

func logf(f string, a ...any) { logd(1, f, a...) }
func logd(d int, f string, a ...any) {
	if verbose {
		fmt.Printf(f, a...)
	}
}

//go:noinline
func (p *page) check(id int) { assert(p.id == id, "want %d got %d", id, p.id) }

//go:noinline
func (p *page) check2(id int) { logf("want %d got %d flags %d", id, p.id, p.flags); p.id++ }

//go:noinline
func order(p *page) (s string) {
	defer func() {
		if e := recover(); e != nil {
			s = fmt.Sprint(e)
		}
	}()
	i := 1000
	next := func() int { i++; return i }
	a := []any{next(), p.id, next(), i}
	i = 7
	p.id = 99
	if i == 7 {
		return fmt.Sprint(a...)
	}
	return ""
}

//go:noinline
func loop(n int) (s string) {
	for k := range n {
		a := []any{k + 1000}
		if k%2 == 1 {
			for range 2 {
				s += fmt.Sprint(a...)
			}
		}
	}
	return
}

//go:noinline
func nilp(p *page) (s string) {
	defer func() {
		if e := recover(); e != nil {
			s = fmt.Sprint(e)
		}
	}()
	a := []any{p.id}
	if verbose {
		return fmt.Sprint(a...)
	}
	return "no panic"
}

func main() {
	p := &page{1000, 2000}
	fmt.Println(testing.AllocsPerRun(100, func() { p.check(1000) }))
	p.check2(1000)
	fmt.Println(p.id)
	fmt.Println(order(&page{id: 5}))
	fmt.Println(loop(4), nilp(nil))
	func() {
		defer func() { fmt.Println(recover()) }()
		p.check(3)
	}()
}
