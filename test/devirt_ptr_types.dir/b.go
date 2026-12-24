// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package b

import "./a"

func F(b bool) { // ERROR "can inline F"
	var i a.I
	if b {
		i = a.New1() // ERROR "inlining call to a.New1"
	} else {
		i = a.New2() // ERROR "inlining call to a.New2"
	}
	i.M() // ERROR "devirtualizing i.M to \*a.t"
}
