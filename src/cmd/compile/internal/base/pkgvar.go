// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package base

// A merged compile works on several packages. The variables that belong to
// one package are registered here, so that the frontend can put a package
// aside and continue with it later. The code generator must not use them,
// because it runs at the same time as the frontend.

type pkgVar struct {
	reset   func()
	save    func() any
	restore func(any)
}

var pkgVars []pkgVar

// PerPackage registers a variable that belongs to the package being compiled.
// Its value at the start of a package is initial(), or zero if that is nil.
func PerPackage[T any](v *T, initial func() T) {
	pkgVars = append(pkgVars, pkgVar{
		reset: func() {
			var x T
			if initial != nil {
				x = initial()
			}
			*v = x
		},
		save:    func() any { return *v },
		restore: func(x any) { *v, _ = x.(T) }, // x is nil for a nil interface
	})
}

// PkgVars has the values of the registered variables for one package.
type PkgVars []any

// ResetPkgVars prepares the registered variables for a new package.
func ResetPkgVars() {
	for _, v := range pkgVars {
		v.reset()
	}
}

// SavePkgVars returns the values of the registered variables.
func SavePkgVars() PkgVars {
	s := make(PkgVars, len(pkgVars))
	for i, v := range pkgVars {
		s[i] = v.save()
	}
	return s
}

// Restore sets the registered variables to the saved values.
func (s PkgVars) Restore() {
	for i, v := range pkgVars {
		v.restore(s[i])
	}
}
