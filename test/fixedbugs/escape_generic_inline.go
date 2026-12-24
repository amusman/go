// runindir -gomodversion "1.27"

// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Test that an argument of a generic function doesn't escape because the
// call came from an inlined function of another package.

package ignored
