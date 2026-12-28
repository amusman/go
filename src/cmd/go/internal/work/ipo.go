// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package work

import (
	"bufio"
	"bytes"
	"cmd/go/internal/base"
	"cmd/go/internal/cfg"
	"cmd/go/internal/load"
	"cmd/go/internal/str"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// This file implements the -ipo flag. See GOIPO.md for the design.
//
// With -ipo, the actions that a link depends on exist in the stub stage:
// they write a package's stub instead of compiling it, and store it in the
// package archive in place of the object file. The link action runs the
// merged compile before the linker.

// ipoStage distinguishes the actions that -ipo needs for one package.
// Actions of different stages have different object directories.
type ipoStage struct {
	kind ipoKind
	prog *load.Package // for ipoRef, the main package
}

type ipoKind int

const (
	ipoNone ipoKind = iota // ordinary compile
	ipoStub                // write a stub
	ipoRef                 // ordinary compile for the comparison of -ipo=verify
)

// ipoActive reports whether the command supports -ipo.
var ipoActive bool

// ipoFlag implements the -ipo flag. IsBoolFlag makes a bare -ipo mean -ipo=on.
type ipoFlag struct{}

// AddIPOFlag adds the -ipo flag to cmd.
func AddIPOFlag(cmd *base.Command) {
	cmd.Flag.Var(ipoFlag{}, "ipo", "optimize whole programs: off, on, or verify")
}

func (ipoFlag) String() string { return cfg.BuildIPO }

func (ipoFlag) Set(value string) error {
	switch value {
	case "off", "on", "verify":
		cfg.BuildIPO = value
	case "true":
		cfg.BuildIPO = "on"
	case "false":
		cfg.BuildIPO = "off"
	default:
		return fmt.Errorf("invalid -ipo value %q (want off, on, or verify)", value)
	}
	return nil
}

func (ipoFlag) IsBoolFlag() bool { return true }

// CheckIPOFlags validates the mode before package loading. It is called by
// the commands that support -ipo.
func CheckIPOFlags() {
	ipoActive = cfg.BuildIPO != "off"
	if !ipoActive {
		return
	}
	switch {
	case cfg.BuildToolchainName != "gc":
		base.Fatalf("go: -ipo is only supported with the gc toolchain")
	case cfg.BuildBuildmode == "plugin", cfg.BuildBuildmode == "shared":
		base.Fatalf("go: -ipo is not supported with -buildmode=%s", cfg.BuildBuildmode)
	case cfg.BuildLinkshared:
		base.Fatalf("go: -ipo is not supported with -linkshared")
	case cfg.BuildCover:
		base.Fatalf("go: -ipo is not supported with -cover")
	case cfg.BuildIPO == "verify" && cfg.CmdName != "build":
		base.Fatalf("go: -ipo=verify is only supported by go build")
	}
}

func ipoVerify() bool { return ipoActive && cfg.BuildIPO == "verify" }

// ipoDefaultStage returns the stage of actions that are not created for a
// link. The tests that go test links use the actions it creates before, and
// go vet needs no more than a stub's export data.
func ipoDefaultStage() ipoStage {
	if ipoActive && cfg.CmdName == "test" {
		return ipoStage{kind: ipoStub}
	}
	return ipoStage{}
}

// inIPOStage calls f to create actions of a stage.
func (b *Builder) inIPOStage(s ipoStage, f func()) {
	defer func(old ipoStage) { b.ipoStage = old }(b.ipoStage)
	b.ipoStage = s
	f()
}

// addIPORef makes the link action a, whose other dependencies are complete,
// depend on ordinary compiles of the program's packages too.
func (b *Builder) addIPORef(a *Action) {
	// The indexes of source files show up in the debug info, so both
	// builds have to number them in the same way.
	files := &Action{
		Mode:   "ipo files",
		Deps:   slices.Clone(a.Deps),
		Objdir: b.NewObjdir(),
		Actor:  ActorFunc((*Builder).ipoWriteFiles),
	}
	files.Target = files.Objdir + "files"

	var pkgs []*load.Package
	for _, d := range a.Deps {
		if d.Mode == "build" {
			pkgs = append(pkgs, d.Package)
		}
	}
	ref := &Action{Mode: "ipo reference"}
	b.inIPOStage(ipoStage{ipoRef, a.Package}, func() {
		for _, p := range pkgs {
			export := b.BuildExportAction(ModeBuild, ModeBuild, p)
			export.Deps = append(export.Deps, files)
			ref.Deps = append(ref.Deps, b.CompileAction(ModeBuild, ModeBuild, p))
		}
	})
	a.Deps = append(a.Deps, ref)
	a.ipoRef = ref.Deps
}

// ipoStubEntry is the name of the archive entry that holds a stub.
const ipoStubEntry = "_go_.ipo"

// ipoStubHeader is the part of a stub's header that the go command uses.
type ipoStubHeader struct {
	Files []string
}

// ipoOpenStub returns a reader for the stub in an archive, and the offset
// of the archive entry after it.
func ipoOpenStub(f *os.File) (stub *io.SectionReader, next int64, err error) {
	const magic = "!<arch>\n"
	off := int64(len(magic))
	for {
		var h [60]byte
		if _, err := f.ReadAt(h[:], off); err != nil {
			return nil, 0, fmt.Errorf("%s: no stub: %v", f.Name(), err)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(string(h[48:58])), 10, 64)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: malformed archive", f.Name())
		}
		off += int64(len(h))
		if strings.TrimSpace(string(h[:16])) == ipoStubEntry {
			return io.NewSectionReader(f, off, size), off + size + size&1, nil
		}
		off += size + size&1
	}
}

// ipoWriteFiles writes the table of source files that a merged compile of
// a's dependencies starts with.
func (b *Builder) ipoWriteFiles(ctx context.Context, a *Action) error {
	a.built = a.Target
	if err := b.Shell(a).Mkdir(a.Objdir); err != nil {
		return err
	}
	if cfg.BuildN {
		return nil
	}
	names := []string{"<autogenerated>"}
	seen := map[string]bool{names[0]: true}
	for _, d := range ipoOrder(a.Deps) {
		h, err := ipoReadHeader(d.built)
		if err != nil {
			return err
		}
		for _, name := range h.Files {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return b.Shell(a).writeFile(a.Target, []byte(strings.Join(names, "\n")+"\n"))
}

func ipoReadHeader(file string) (*ipoStubHeader, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stub, _, err := ipoOpenStub(f)
	if err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(stub).ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	h := new(ipoStubHeader)
	if err := json.Unmarshal(line, h); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	return h, nil
}

// ipoOrder returns the build actions of a program's packages, imports
// first. It doesn't depend on the order of deps, except for the main
// package, which is the first one.
//
// Like the link action, it identifies packages by import path: with
// -pgo=auto, a test can import several copies of a package that differ
// only in the program they were made for, and deps has one of them.
func ipoOrder(deps []*Action) []*Action {
	builds := make(map[string]*Action)
	var paths []string
	for _, d := range deps {
		if d.Mode == "build" && d.ipoStage.kind == ipoStub && builds[d.Package.ImportPath] == nil {
			builds[d.Package.ImportPath] = d
			paths = append(paths, d.Package.ImportPath)
		}
	}
	slices.Sort(paths)

	var order []*Action
	seen := make(map[string]bool)
	var visit func(path string)
	visit = func(path string) {
		a := builds[path]
		if a == nil || seen[path] {
			return
		}
		seen[path] = true
		for _, p := range a.Package.Internal.Imports {
			visit(p.ImportPath)
		}
		order = append(order, a)
	}
	for _, path := range paths {
		visit(path)
	}
	return order
}

// ipoSema limits the number of merged compiles that run at the same time,
// because each needs the memory for a whole program.
var ipoSema = sync.OnceValue(func() chan bool { return make(chan bool, max(1, cfg.BuildP/4)) })

// ipoCompile runs the merged compile for the link action a. It writes one
// archive for each package and returns their names.
func (b *Builder) ipoCompile(a *Action) (map[*load.Package]string, error) {
	sh := b.Shell(a)
	dir := a.Objdir + "ipo" + string(filepath.Separator)
	if err := sh.Mkdir(dir); err != nil {
		return nil, err
	}

	order := ipoOrder(a.Deps)
	built := make(map[*load.Package]string)
	var config, libs bytes.Buffer
	for i, d := range order {
		out := dir + fmt.Sprintf("%04d.a", i)
		built[d.Package] = out
		fmt.Fprintf(&config, "%s %s\n", d.built, out)
		if d.Package != a.Package {
			// The linker loads the main package on its own, last.
			fmt.Fprintln(&libs, d.Package.ImportPath)
		}
		if d.Package.Internal.FuzzInstrument {
			return nil, errors.New("-ipo does not support fuzzing")
		}
		if d.Package.Standard && d.Package.ImportPath == "simd" {
			return nil, errors.New("-ipo does not support programs that import package simd")
		}
		if got, want := d.Package.Internal.Gcflags, a.Package.Internal.Gcflags; !slices.Equal(got, want) {
			return nil, fmt.Errorf("-ipo needs the same compiler flags for all packages, but has %q for %s and %q for %s\n\tuse -gcflags=all=...",
				want, a.Package.ImportPath, got, d.Package.ImportPath)
		}
	}
	if err := sh.writeFile(dir+"compile.cfg", config.Bytes()); err != nil {
		return nil, err
	}
	if err := sh.writeFile(dir+"liborder", libs.Bytes()); err != nil {
		return nil, err
	}

	p := a.Package
	flags := []string{"-ipomerge=" + dir + "compile.cfg", "-p", "main", "-o", os.DevNull, "-linkobj", os.DevNull}
	if ipoVerify() {
		flags = append(flags, a.ipoRef[0].Deps[0].ipoGcFlags()...)
	}
	if cfg.BuildContext.InstallSuffix != "" {
		flags = append(flags, "-installsuffix", cfg.BuildContext.InstallSuffix)
	}
	if p.Internal.OmitDebug || cfg.Goos == "plan9" || cfg.Goarch == "wasm" || cfg.Goarch == "wasm32" {
		flags = append(flags, "-dwarf=false")
	}
	if strings.HasPrefix(ToolchainVersion, "go1") && !strings.Contains(os.Args[0], "go_bootstrap") {
		flags = append(flags, "-goversion", ToolchainVersion)
	}
	for _, d := range order[len(order)-1].Deps[0].Deps {
		if d.Mode == "preprocess PGO profile" {
			flags = append(flags, "-pgoprofile="+d.built)
		}
	}

	ipoSema() <- true
	defer func() { <-ipoSema() }()
	c, release := compilerConcurrency()
	defer release()
	if c > 1 {
		flags = append(flags, fmt.Sprintf("-c=%d", c))
	}
	out, err := sh.runOut(base.Cwd(), cfgChangedEnv, cfg.BuildToolexec, base.Tool("compile"), flags, forcedGcflags, p.Internal.Gcflags)
	if err := sh.reportCmd("", "", out, err); err != nil {
		return nil, err
	}
	if cfg.BuildN {
		return built, nil
	}

	// Add the objects that don't come from the compiler.
	for _, d := range order {
		if err := ipoCopyObjects(built[d.Package], d.built); err != nil {
			return nil, err
		}
	}
	return built, nil
}

// ipoFiles returns the file table that an export action of the reference
// build depends on.
func (a *Action) ipoFiles() string {
	for _, d := range a.Deps {
		if d.Mode == "ipo files" {
			return d.Target
		}
	}
	panic("internal error: no table of source files")
}

// ipoCopyObjects appends the entries that follow the stub in the archive
// src to the archive dst.
func ipoCopyObjects(dst, src string) (err error) {
	r, err := os.Open(src)
	if err != nil {
		return err
	}
	defer r.Close()
	_, next, err := ipoOpenStub(r)
	if err != nil {
		return err
	}
	if _, err := r.Seek(next, io.SeekStart); err != nil {
		return err
	}
	w, err := os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	_, err = io.Copy(w, r)
	return err
}

// ipoLink runs the merged compile and the linker for the link action a. For
// -ipo=verify, it also links the reference and compares.
func (b *Builder) ipoLink(a *Action, importcfg string) error {
	built, err := b.ipoCompile(a)
	if err != nil {
		return err
	}
	dir := a.Objdir + "ipo" + string(filepath.Separator)
	archive := func(d *Action) string { return built[d.Package] }
	if err := b.writeLinkImportcfg(a, importcfg, archive); err != nil {
		return err
	}
	if !ipoVerify() {
		err := BuildToolchain.ld(b, a, a.Target, importcfg, built[a.Package])
		if err == nil && !cfg.BuildWork {
			err = b.Shell(a).RemoveAll(dir)
		}
		return err
	}

	// The first package that defines a duplicate symbol provides it, and
	// a merged compile makes other duplicates.
	a.ipoLdflags = []string{"-liborder=" + dir + "liborder"}
	if err := BuildToolchain.ld(b, a, a.Target, importcfg, built[a.Package]); err != nil {
		return err
	}
	ref := make(map[*load.Package]string)
	for _, d := range a.ipoRef {
		ref[d.Package] = d.built
	}
	archive = func(d *Action) string { return ref[d.Package] }
	if err := b.writeLinkImportcfg(a, dir+"importcfg.ref", archive); err != nil {
		return err
	}
	if err := BuildToolchain.ld(b, a, dir+"ref", dir+"importcfg.ref", ref[a.Package]); err != nil {
		return err
	}
	if cfg.BuildN {
		return nil
	}
	got, err := os.ReadFile(a.Target)
	if err != nil {
		return err
	}
	want, err := os.ReadFile(dir + "ref")
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		cfg.BuildWork = true // keep the files
		return fmt.Errorf("-ipo=verify: binaries differ\n\tseparate compiles: %s\n\tmerged compile:    %s", dir+"ref", a.Target)
	}
	fmt.Fprintf(os.Stderr, "go: -ipo=verify: %s: identical binaries (%d packages)\n", a.Package.ImportPath, len(built))
	return nil
}

// ipoGcFlags returns the compiler flags for a's stage.
func (a *Action) ipoGcFlags() []string {
	switch a.ipoStage.kind {
	case ipoStub:
		return str.StringList("-ipowrite=" + a.Objdir + ipoStubEntry)
	case ipoRef:
		// An ordinary compile may leave a generic function to an imported
		// package that compiled it. It can't use what escape analysis
		// found about that function then, but a merged compile can.
		return str.StringList("-filetable="+a.ipoFiles(), "-d=genericsdedup=0")
	}
	return nil
}
