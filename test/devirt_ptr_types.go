// errorcheckdir -0 -m

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Test that a variable of interface type with several assignments of the
// same pointer type from another package is devirtualized.

package ignored
