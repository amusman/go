# GOIPO

GOIPO is an experimental whole-program optimization mode for the gc
toolchain: `go build -ipo=on`. It checks every package separately, then
compiles all packages of the program in one compiler process.

## Pipeline

1. **Stub.** For each package, parse and type-check the source. Write its
   unified IR (the stub), the calls it contains, the export data that
   dependents need for type checking, and `go_asm.h`. Generate no code. Stubs
   are cached like any build output.
2. **Merge.** One process reads the stubs of all packages of a program and
   adds up the calls. Then it compiles package after package, imports first,
   each to its own object file.
3. **Link** as usual.

`-ipo=verify` checks the machinery: it runs the pipeline with every
optimization turned off, compiles the packages separately as well, and
requires identical linked binaries. Some details of an ordinary build depend
on what a process has compiled before. For these, both builds use a rule that
doesn't (`-filetable` in the compiler, `-liborder` in the linker):

* a fixed order of source files, packages, and duplicate symbols;
* names of temporaries that count per function, not per package;
* every generic instance is compiled again in each package that needs it,
  and export data has every function body that is available.

A program is one linked binary and gets one merged compile. The mode works
with `go build`, `go install`, and `go test` (verify: `go build` only).
Packages that are not part of a program are compiled as usual. All packages
of a program need the same compiler flags (`-gcflags=all=...`). Plugins,
shared libraries, `-cover`, fuzzing, and package `simd` are not supported.

`-ipo` is expected to work together with `-pgo`, including `-pgo=auto`. The
merged compile gets the program's profile and uses it like separate compiles
do. The gains overlap, because PGO already inlines most of the hot calls that
`-ipo` finds. Only `-ipo=verify` can report a difference with a profile: there,
the inlining cost of a generic instance depends on the package that uses it.

## Rules

* Without optimizations, a merged compile gives the same binary as separate
  compiles.
* Every function belongs to one output package. What ends up in its object
  file, such as symbols and name counters, is kept per package. Types and
  declarations are shared.
* A generic instance is compiled once, for the first package that needs it.
* Escape analysis runs after all inlining of a function, as in an ordinary
  build. No tags are carried from one compile to another.
* Facts may only affect how good the code is, never whether it is correct.
* Every optimization has a `-d` flag that turns it off.

## Single-call-site inlining (`-d=iposingle`)

A function that is called in one place in the source of the whole program can
be inlined there whatever its size, up to a cost of 800. The function itself
is still compiled; the linker drops it if nothing refers to it.

The calls are counted in the source, before any inlining, so inlining needs
no second pass. The count is rough: if `g` has the only call of `f`, and `g`
is itself inlined in many places, `f` must not be copied to all of them.
Therefore the larger budget applies only

* in the body of `g` itself, and
* in a copy of `g` that was made because `g` has one call site too.

In other copies of `g`, the ordinary budget decides. So code can only be
duplicated where the original stays in the program too, for example because
its address is taken.

* Only calls in code that the program can reach count. A method is reachable
  if a method of that name is called through an interface.
* A call in a generic function counts twice, since there can be several
  instances.
* A function that calls itself doesn't qualify.
* A function with a loop qualifies only if it has a single call site. Next to
  the loop, the cost of the call hardly matters, but inside a big caller the
  loop can lose registers and spill in every iteration. `-d=ipoloops=0` leaves
  out all functions with loops, 1 none; the default is 2.
* One function takes in at most a cost of 5000 this way. Otherwise the
  thousands of rewrite rules in `cmd/compile` become a few huge functions.
* The runtime is left out.

It only adds inlining: whatever an ordinary build inlines is still inlined.

## Functions with a few call sites (`-d=ipofew=N`)

The same works for a function with n call sites if the copies stay small: its
cost may be up to N/(n-1), so all calls together add at most about N. The
default is 320, and 0 turns it off. The other rules are those for a single
call site.

`-d=ipomaxcost` (800) and `-d=ipomaxgrowth` (5000) change the limits for both.

## Results

All on arm64, compared with `-ipo=off` of the same toolchain. Mean time of 100
**bent** benchmarks, 3 code layouts on the server and the Mac, 1 on the board:

| | `ipoloops=0` | default |
|---|---:|---:|
| 12-core board | -2.1% | -2.7% |
| 96-core server | -2.4% | -3.1% |
| Apple M4 Pro | -2.6% | -2.8% |

On the server and the Mac, about 30 benchmarks are clearly faster and 1 to 3
slower. The mean of five **sweet** applications on the server is -1.0%, and
-1.6% with `ipoloops=0`. So inlining functions with loops didn't help the
applications there, though it did help most of them on the board (below).

The other numbers are from the board. **bent** with other limits; "text" is the
mean of 47 test binaries, "large" is the text size of the `minio` tests, the
largest binary:

| `ipofew` | `ipomaxcost` | loops | runs | time | text | large |
|---:|---:|---|---:|---:|---:|---:|
| 0 | 800 | yes | 10 | -1.6% | -0.7% | +2.9% |
| 160 | 800 | yes | 10 | -2.0% | -0.3% | +3.6% |
| 320 | 400 | yes | 10 | -2.6% | +1.3% | +3.9% |
| 320 | 800 | no | 6 | -2.1% | +0.6% | +2.8% |
| **320** | **800** | **single** | 6 | **-2.7%** | **+0.5%** | **+4.9%** |

The last two rows were measured together. "Single" is `-d=ipoloops=2`, the
default. With a limit of 400, the few benchmarks that allocate less no longer
do.

**sweet**, CPU cycles, mean of 4 to 6 code layouts:

| | `ipoloops=0` | default |
|---|---:|---:|
| `esbuild` ThreeJS | -2.2% | -1.9% |
| `etcd` stm | -1.8% | -2.0% |
| `etcd` put | -0.8% | -1.2% |
| `cockroachdb` kv0, server, per operation | -1.6% | -2.3% |
| `cockroachdb` kv95, server, per operation | -1.6% | -2.3% |
| `go-build` tsgo | -1.7% | -2.2% |
| `go-build` pkgsite | -1.0% | -1.0% |
| `markdown` | -0.6% | -1.1% |
| `gopher-lua` | -0.1% | +0.2% |
| `tile38` queries | +0.3% | |

* The standard errors are 0.1 to 0.4 points, 0.6 for `tile38`.
* `go-build` is the same ordinary build, done by a go command, compiler,
  assembler, and linker that were built with `-ipo=on`.
* The text of `cockroachdb` (185 MB) grows by 2.9%, and by 1.6% with
  `ipoloops=0`.
* Code layout alone moves a benchmark by several percent, so one binary per
  configuration proves little about a single benchmark. So does the place of
  data on the stack: `AddItems` in bent is 3% to 6% slower on all three machines
  in nearly all layouts, but not on the board once the stack starts at a random
  offset.
* The layouts shuffle whole packages, with a patched linker.
  `-ldflags=-randlayout=N` shuffles every function. That makes `cockroachdb`
  30% slower and overstates the gain of inlining (-4.3% and -5.0%).
* Without the loop rule, a benchmark of `goawk` lost 4%, and `markdown` lost
  2% with `ipofew` 320 and `ipomaxcost` 400. With the default, `markdown` still
  loses 1.4% on the server, and `SimpleBuiltins` of `goawk` 3% on the board and
  9% on the Mac: functions with loops are inlined into the big interpreter
  function, which then executes more instructions.

## Costs

* A change in any package repeats the merged compile of the whole program.
  Only the stubs of unchanged packages are reused. On 12 arm64 cores:

  | | off | on |
  |---|---:|---:|
  | `cmd/go`, one package changed | 4 s | 28 s |
  | `cmd/go`, empty cache | 10 s | 26 s |
  | `esbuild`, empty cache | 8 s | 20 s |
  | `pkgsite`, empty cache | 21 s | 59 s |
  | `tsgo`, empty cache | 27 s | 46 s |
  | `cockroachdb`, empty cache | 4.5 min | 6.5 min |

  Except for `cockroachdb`, whose CPU time was not compared, the CPU time
  grows by 12% to 37%. The merged compile of `cockroachdb` needs
  6 to 7 GB of memory, the largest process of an ordinary build 3.4 GB.
* Packages are compiled one after another; only code generation uses several
  cores.
* `go test` compiles each test binary as a program of its own, including the
  standard library.

## Later

* **Whole-program phases**: inline all packages, then analyze all, then
  generate code. Needed once a fact flows from callers to callees or depends
  on the result of inlining.
* **Constructor inlining** is the first user: it needs to know, before
  inlining, what escapes and which callers keep the result. In `goipo-review`
  it raised the gain from 1.3% to 4.4%, or to 2.2% without one benchmark that
  became 89% faster.
* An exact call count after inlining, if the rough one misses much.
* **Function order.** 68% of the cycles of `cockroachdb` are front-end stalls.
  Placing callers next to callees, by a CPU profile, saved 8% to 13% there
  without any inlining, and nothing in `cmd/compile`. The linker could do it
  in every build mode. A static call graph is too weak a guide for it.
* `go version -m` doesn't show `-ipo` yet.
