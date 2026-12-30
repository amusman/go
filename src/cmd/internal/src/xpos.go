// Copyright 2016 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// This file implements the compressed encoding of source
// positions using a lookup table.

package src

import "fmt"

// XPos is a more compact representation of Pos.
type XPos struct {
	index int32
	lico
}

// NoXPos is a valid unknown position.
var NoXPos XPos

// IsKnown reports whether the position p is known.
// XPos.IsKnown() matches Pos.IsKnown() for corresponding
// positions.
func (p XPos) IsKnown() bool {
	return p.index != 0 || p.Line() != 0
}

// Before reports whether the position p comes before q in the source.
// For positions with different bases, ordering is by base index.
func (p XPos) Before(q XPos) bool {
	n, m := p.index, q.index
	return n < m || n == m && p.lico < q.lico
}

// SameFile reports whether p and q are positions in the same file.
func (p XPos) SameFile(q XPos) bool {
	return p.index == q.index
}

// SameFileAndLine reports whether p and q are positions on the same line in the same file.
func (p XPos) SameFileAndLine(q XPos) bool {
	return p.index == q.index && p.lico.SameLine(q.lico)
}

// After reports whether the position p comes after q in the source.
// For positions with different bases, ordering is by base index.
func (p XPos) After(q XPos) bool {
	n, m := p.index, q.index
	return n > m || n == m && p.lico > q.lico
}

// WithNotStmt returns the same location to be marked with DWARF is_stmt=0
func (p XPos) WithNotStmt() XPos {
	p.lico = p.lico.withNotStmt()
	return p
}

// WithDefaultStmt returns the same location with undetermined is_stmt
func (p XPos) WithDefaultStmt() XPos {
	p.lico = p.lico.withDefaultStmt()
	return p
}

// WithIsStmt returns the same location to be marked with DWARF is_stmt=1
func (p XPos) WithIsStmt() XPos {
	p.lico = p.lico.withIsStmt()
	return p
}

// WithBogusLine returns a bogus line that won't match any recorded for the source code.
// Its use is to disrupt the statements within an infinite loop so that the debugger
// will not itself loop infinitely waiting for the line number to change.
// gdb chooses not to display the bogus line; delve shows it with a complaint, but the
// alternative behavior is to hang.
func (p XPos) WithBogusLine() XPos {
	if p.index == 0 {
		// See #35652
		panic("Assigning a bogus line to XPos with no file will cause mysterious downstream failures.")
	}
	p.lico = makeBogusLico()
	return p
}

// WithXlogue returns the same location but marked with DWARF function prologue/epilogue
func (p XPos) WithXlogue(x PosXlogue) XPos {
	p.lico = p.lico.withXlogue(x)
	return p
}

// LineNumber returns a string for the line number, "?" if it is not known.
func (p XPos) LineNumber() string {
	if !p.IsKnown() {
		return "?"
	}
	return p.lico.lineNumber()
}

// ColumnNumber returns a string for the column number, "?" if it is not known.
func (p XPos) ColumnNumber() string {
	if !p.IsKnown() {
		return "?"
	}
	return fmt.Sprintf("%d", p.lico.Col())
}

// FileIndex returns a smallish non-negative integer corresponding to the
// file for this source position.  Smallish is relative; it can be thousands
// large, but not millions.
func (p XPos) FileIndex() int32 {
	return p.index
}

func (p XPos) LineNumberHTML() string {
	if !p.IsKnown() {
		return "?"
	}
	return p.lico.lineNumberHTML()
}

// AtColumn1 returns the same location but shifted to column 1.
func (p XPos) AtColumn1() XPos {
	p.lico = p.lico.atColumn1()
	return p
}

// A PosTable tracks Pos -> XPos conversions and vice versa.
// Its zero value is a ready-to-use PosTable.
type PosTable struct {
	shared   *posBases
	baseList []*PosBase // the bases in shared when t was last changed

	// By base index: 1 + index in FileTable, or 0. Pages without files are
	// nil, since a table made by Share can use few of many bases.
	fileIndex []*[fileIndexPage]int32
	nameMap   map[string]int // Maps file symbol name to index for debug information.
}

const fileIndexPage = 128

// posBases has the bases that are registered with a PosTable and the tables
// made from it by Share.
type posBases struct {
	list []*PosBase
}

// Share returns a table with the same positions as t and an empty file table.
//
// An XPos of one table is valid in the other if it was made before the table's
// last call to XPos. Calls to XPos of the tables must not overlap, but t.Pos
// and t.FileIndex can be used during calls to XPos of the other table.
func (t *PosTable) Share() PosTable {
	t.init()
	return PosTable{shared: t.shared, baseList: t.shared.list, nameMap: make(map[string]int)}
}

func (t *PosTable) init() {
	if t.shared == nil {
		t.shared = &posBases{list: []*PosBase{nil}}
		t.baseList = t.shared.list
	}
	if t.nameMap == nil {
		t.nameMap = make(map[string]int)
	}
}

// XPos returns the corresponding XPos for the given pos,
// adding pos to t if necessary.
func (t *PosTable) XPos(pos Pos) XPos {
	return XPos{t.baseIndex(pos.base), pos.lico}
}

func (t *PosTable) baseIndex(base *PosBase) int32 {
	if base == nil {
		return 0
	}
	t.init()

	if base.index == 0 {
		base.index = int32(len(t.shared.list))
		t.shared.list = append(t.shared.list, base)
	} else if int(base.index) >= len(t.shared.list) || t.shared.list[base.index] != base {
		panic("PosBase already registered with a PosTable")
	}
	if len(t.baseList) != len(t.shared.list) {
		t.baseList = t.shared.list
	}

	i := int(base.index)
	if n := i/fileIndexPage + 1; n > len(t.fileIndex) {
		t.fileIndex = append(t.fileIndex, make([]*[fileIndexPage]int32, n-len(t.fileIndex))...)
	}
	page := t.fileIndex[i/fileIndexPage]
	if page == nil {
		page = new([fileIndexPage]int32)
		t.fileIndex[i/fileIndexPage] = page
	}
	if page[i%fileIndexPage] == 0 {
		fileIndex, ok := t.nameMap[base.absFilename]
		if !ok {
			fileIndex = len(t.nameMap)
			t.nameMap[base.absFilename] = fileIndex
		}
		page[i%fileIndexPage] = int32(fileIndex) + 1
	}
	return base.index
}

// Preload adds files to the file table of t, which must be empty.
func (t *PosTable) Preload(files []string) {
	if len(t.nameMap) != 0 {
		panic("Preload of a PosTable that is in use")
	}
	t.init()
	for _, f := range files {
		if _, ok := t.nameMap[f]; !ok {
			t.nameMap[f] = len(t.nameMap)
		}
	}
}

// Pos returns the corresponding Pos for the given p.
// If p cannot be translated via t, the function panics.
func (t *PosTable) Pos(p XPos) Pos {
	var base *PosBase
	if p.index != 0 {
		base = t.baseList[p.index]
	}
	return Pos{base, p.lico}
}

// FileIndex returns the index of the file of pos in the FileTable of t. It
// panics if the file is not in that table. If pos has no PosBase, the result
// is -1.
func (t *PosTable) FileIndex(pos Pos) int {
	b := pos.base
	if b == nil {
		return -1
	}
	if i := int(b.index); i/fileIndexPage < len(t.fileIndex) {
		if page := t.fileIndex[i/fileIndexPage]; page != nil && page[i%fileIndexPage] != 0 {
			return int(page[i%fileIndexPage]) - 1
		}
	}
	if i, ok := t.nameMap[b.absFilename]; ok {
		return i // from Preload, or registered with another PosBase
	}
	panic("PosBase has no file index")
}

// FileTable returns a slice of all files used to build this package.
func (t *PosTable) FileTable() []string {
	// Create a LUT of the global package level file indices. This table is what
	// is written in the debug_lines header, the file[N] will be referenced as
	// N+1 in the debug_lines table.
	fileLUT := make([]string, len(t.nameMap))
	for str, i := range t.nameMap {
		fileLUT[i] = str
	}
	return fileLUT
}
