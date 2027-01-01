# AGENTS.md

This file provides guidance for coding agents working in this repository.

Markst implements the Typst markup language in Go and renders it to HTML. The
`syntax` package tracks the upstream `typst-syntax` crate; the rest of the
pipeline is markst's own.

## Build & Test Commands

```bash
go build ./...                                  # Build all packages
go test ./...                                   # Run all tests
go test ./syntax/parser                         # Run single package tests
go test ./syntax/parser -update                 # Regenerate golden files
go test -v -run TestName ./syntax/parser        # Run a specific test
go generate ./...                               # Regenerate stringers, field accessors, symbol tables
```

## Architecture

Five stages, source to output:

**Scanner → Parser → Analyzer → Evaluator → Renderer**

**source → tokens → syntax tree → IR (SSA) → content → HTML**

### Packages

- **`markst`** (root) — The public API. `Compile(ctx context.Context, src []byte, opts ...Option) (*value.Document, []Diagnostic, error)` runs the full pipeline, and canceling ctx aborts an evaluation the source would otherwise run forever; `CompileLibrary(ctx context.Context, name string, src []byte, opts ...Option)` does the same for a document whose exports become a `*Library` other documents can use. `FormatDiagnostics(w io.Writer, diags []Diagnostic) error` formats diagnostics with origin, line, column, and call trace. `Outline(t value.Tree) []*Section` and `Query(t value.Tree, label name.Name) []value.Value` read a compiled document. Options: `WithName`, `WithLibrary`, `WithBindings`, `WithIndex`, `WithNow`.
- **`syntax`** — Core types shared across stages: `Kind` enum (~150 token/node types), `Node` interface (`Leaf`, `Inner`, `Error`), `Span` (byte offsets), `Source` (offset↔line/col mapping), `Mode` (Markup/Math/Code), `Set` (bitset for kind matching). Also `syntax/convert` for parsing literal text (e.g. `ParseInt`).
  - **A node has no text of its own.** `Node` is a `Kind` and a `Span`; `syntax.Text(src, n)` reads a node's text off the source, which works because a node's text is exactly the source it spans — the scanner reads every token out of `src`, and an inner node runs from its first child to its last. A `Leaf` is 16 bytes and scanning allocates nothing per token. `RootNode.Src` carries the source so a tree stays readable; the parser has `p.text(n)`, and the analyzer converts the source to a string once (`analyzer.text`) so `analyzer.str(n)` hands out slices of it.
  - **`syntax.Arena`** (`syntax/arena.go`) allocates `Leaf`/`Inner`/`Error` nodes and children slices in slab blocks rather than one at a time. The scanner owns one (`Scanner.Arena()`) and the parser borrows it, so tokens and the tree over them share blocks. `NewLeaf`/`NewInner`/`NewError` remain for callers building a tree by hand.
- **`syntax/scanner`** — Tokenizer. Produces `(Kind, Node)` pairs. Handles markup, code, and math modes. Creates `KindError` nodes for lexical errors.
- **`syntax/parser`** — Recursive descent parser. Entry point: `Parse(src []byte) syntax.RootNode`. Produces an AST of `syntax.Inner`/`syntax.Leaf` nodes.
  - **Nesting is capped** (`syntax/parser/depth.go`). Past `maxDepth` levels the parser stops descending and replaces the construct it gave up on with a "maximum parsing depth exceeded" error node covering its source, because deep enough input would otherwise exhaust the goroutine stack — a crash no caller can recover from. `enterDepth`/`leaveDepth` count a level; `checkDepth` reports the same error for a whole sequence, so a parse that is already too deep gives one error rather than one per expression. The limit and the message are Typst's.
- **`syntax/analyzer`** — Semantic analysis. Entry point: `Analyze(n syntax.RootNode, opts ...Option) *expr.Module`. Lowers the AST to SSA-form IR and resolves free names to constants; errors are emitted as `expr.Error` instructions in the IR rather than returned. Drives the `expr.Builder` API.
  - **The universe scope is shared.** `analyzer.universe` builds the binding-per-builtin map once (`sync.OnceValue`) and every analysis starts from it, pushing a scope of its own for `WithBindings` to write into, so nothing mutates the shared one. Copying it per analysis was one of the more expensive things an analysis did.
- **`expr`** — SSA-form intermediate representation using basic block arguments (BBA): join values are first-class block parameters, and predecessor terminators carry the args that flow into them. A `Module` is a top-level `Function` plus nested closures. Each `Function` is a CFG of `BasicBlock`s; SSA values are `Ref`s indexing the per-call runtime value table (sized by `Function.NumRefs`). Producers carry their own `Ref`: instructions via embedded `instr.result`, block params via `BlockParam.result`, parameters via `Param.Ref`, captures via `Function.Captures`, and the closure self-reference via `Function.SelfRef`. There is no `Function.Defs` slice or `Def` interface; the runtime table is dense after `Builder.Finalize`. Blocks end in a `Terminator` (`Jump`, `Branch`, `Return`, `Unreachable`); one that closes a loop reports `Backedge()`, which is where the evaluator checks for cancellation. `Jump.Args` / `Branch.ThenArgs` / `Branch.ElseArgs` carry the values bound into the successor's `BlockParam`s; the evaluator binds them directly at terminator dispatch (no separate phi-resolution step). `FormatModule` / `FormatFunction` produce textual SSA dumps for tests (`bN(vX, vY):` headers, `jump bM(...)`, `branch v, bM(...), bN(...)`).
- **`eval`** — Evaluator. Entry point: `Eval(ctx context.Context, mod *expr.Module, opts ...Option) (*value.Document, Diagnostics, error)`, where `Diagnostics` bundles the run's warnings and errors and the error is non-nil only when ctx canceled the run. `EvalExports` returns an `Exports` (bindings plus the body a library discards) on the same terms. Free names are already resolved by the analyzer, so the evaluator needs no scope of its own. `frame.get(ref)` reads the per-call `vals []value.Value` table directly — operands have already been remapped by `Finalize`, so no resolution step is needed at runtime.
  - **Evaluation stops.** An error is a poison `*value.Error` that travels along data flow, so a loop whose condition does not read it has nothing to end it. Three things bound a run. A module with `ParseErrors` is not run at all (`runTop`), which is what Typst's `eval` does with `root.errors_and_warnings()`: a source that does not parse has no meaning to evaluate. A loop takes an `expr.ErrorMark` before its header and compares with `expr.ErrorSince` at every back edge, the continue sites included, so the first diagnostic anywhere in the body leaves through the exit block; the value the body produces cannot serve, because the joins it passes through drop error items. And canceling the caller's context sets `session.stopped`, which `runFunction` reads at loop back edges and function entry — the only places a run repeats work without bound. `session.errorSeq` counts every `recordError` call, the deduplicated ones included, which is what `ErrorSince` compares.
  - **Math call fallback.** In math, calling something that isn't a function is juxtaposition, not an error: `$sin(x)$` builds the same content as `$sin (x)$`. The analyzer attaches an `expr.MathFallback` to the `Call` — the argument cells and their `,`/`;` separators in source order — unless it can already see that the callee is callable (`mathCalleeIsFunc`), and `evalCall` takes it whenever `calleeFunc` finds no function. Named and spread arguments carry a precomputed diagnostic instead: they mean nothing outside a real call.
  - **References resolve last.** `@x` and the `ref` builtin both evaluate to a `value.Ref` and record the reference on the session (`session.pendingRefs`, deduplicated by reference and source). `session.checkRefs` runs after realization — after show rules have run and the document tree is settled — and verifies that each target appears on exactly one explicit (non-auto) element in the realized document, reporting missing or ambiguous labels. Repeated labels on multiple elements (including `#metadata`) are allowed without warning when nothing references them. The builtin reports what it builds through `value.FunctionCallContext.Refs`, a `value.RefRecorder` the frame implements, since `builtin` cannot see the evaluator.
  - **Automatic heading labels** (`eval/autolabel.go`) run at the end of realization, so they see the text show rules produced and the labels those rules attached. Every unlabeled heading gets a `value.Label` derived from its text with `Auto: true`, deduplicated against every label the document uses. The slug follows goldmark's `parser.WithAutoHeadingID()` — separators are not collapsed, empty is `heading`, duplicates get `-1`, `-2` — except that non-ASCII letters are kept rather than dropped. Generated labels are deliberately *not* added to `session.labels`: `@ref` and `#show <x>:` resolve only what the source wrote, so a reference never resolves a generated label.
- **`value`** — Runtime values (`Const`, `Ident`, `None`, `Bool`, `Int`, `Float`, `Str`, `Array`, `Dict`, `Function`, etc.), error types (`ArgErrorPosf`, `ArgErrorNamedf`), and content types.
  - **Walking content.** `Preorder(c, kinds) iter.Seq[Cursor]` (`value/cursor.go`) is the only traversal: it yields a `Cursor` per element whose kind is in the `KindSet`, descends through the rest, stops on `break`, and prunes on `Cursor.SkipChildren()`. A cursor also reports its chain (`Parent`, `Depth`, `Enclosing`, `Path`) and is valid only inside the loop body — the chain lives on the walk's own stack. The per-element `inspect` methods and the `ElemKind` enum are generated by `internal/fieldaccessgen`; the four hand-written content types (`Styled`, `StyleUpdate`, `StateUpdate`, `Custom`) carry theirs in `value/cursor.go`.
  - **`Index`** (`value/index.go`) records a content tree flat — one 40-byte entry per element, carrying the union of the kinds in its subtree — so `Index.Preorder` steps over a subtree that holds none of the kinds asked for. It yields the same cursors in the same order as `Preorder`, which is the contract `TestIndexWalksLikeTheTree` pins. `value.Tree` is the interface both a `*Document` and an `*Index` satisfy; `markst.Outline` and `markst.Query` take one, so a caller passes whichever they have. `markst.Compile(ctx, src, markst.WithIndex(&idx))` fills one — built during realization, where `assignHeadingLabels` then reads its headings off the index instead of walking the document again — and `html.WithIndex` hands it to the renderer for footnote collection. Asking for one costs about a walk plus the records, a few percent of a compile; it pays off only when the document is walked repeatedly — see the `Indexed` benchmarks in `bench_test.go`.
  - **`HTMLElem`** (`value/content.go`, built by `html.elem`) covers markup markst has no element of its own for. Its body is ordinary content, so it realizes like anything else. Two independent questions decide how, both answered by the tag table in `value/htmltags.go`: `HtmlTagBlock` gives the default for `Block` (overridable with `block:`), and `HtmlTagFlow` decides whether the body forms paragraphs — that one is *not* overridable, because `p` is block-level yet holds phrasing content and a paragraph nested in one is markup no browser accepts. `HtmlTagVoid` marks the bodyless elements. Unknown tags are inline with a phrasing body, as in a browser.
- **`html`** — Renders a realized document as HTML. Entry point: `Render(w io.Writer, c value.Content, opts ...Option) error`, which writes a fragment — `*value.Document` renders the whole document, any other content a piece of one. The complete type switch over `value.Content` lives in `html/render.go`; MathML in `html/math.go`; footnote numbering and the endnote list in `html/footnote.go`.
  - **One extension point.** `WithElement(func(*html.Encoder, value.Content) (handled bool, err error))` is consulted before the built-in rendering of every element and stacks, so independent extensions compose. Hooks write through `*html.Encoder` (`Text`, `HTML`, `Start`/`End`, `Content` to recurse, `Default` to decorate rather than replace); it is also an `io.Writer`, which is how an `html/template` fragment lands in the output. The narrow typed options — `WithHeadingLevel`, `WithImageURL`, `WithLinkURL`, `WithLabelURL`, `WithFootnotes`, `WithoutFootnoteList`, `WithoutLabelIDs` — carry global policy a per-element hook would express badly. A `*value.Custom` with no hook to handle it is an error: markst cannot know what a host element means.
- **`builtin`** — Built-in functions and methods. Contains `Universe` (global scope) and `TypeFields` (per-type method dispatch).
- **`types`** — Type constants (`types.Int`, `types.Str`, `types.Array`, etc.) used across packages.
- **`name`** — Interned string handles (`name.Name`, `name.Make`). Equality is O(1) pointer comparison. Used pervasively for identifiers, method names, and parameter names.
- **`smartquote`** — Resolves `'` and `"` to the quotation marks the surrounding content calls for, at presentation time.
- **`internal/slab`** — `slab.Of[T]` allocates values of one type in fixed blocks of 128, handing back pointers that stay valid because a full block is replaced rather than grown. Used for syntax nodes (`syntax.Arena`), `expr.Const` instructions (three quarters of what a document lowers to), and the per-token `value.Text`/`value.MathText` the analyzer builds. It suits values that are made and dropped together; it was measurably not worth it for analyzer scopes, which are too few to fill a block.
- Other `internal` packages: `names` (interned handles for every builtin and parameter name), `symbols` (generated Unicode symbol tables), `ordered` (insertion-ordered map), `formatter` (writes values and content back as markst source, behind `value.FormatValue` / `value.FormatContent`), `graphemes`, `joiner`, `lorem`, plus the test helpers below. `syntax/internal/format` is separate: it renders a syntax tree for parser golden files.

### IR Build Pipeline (`Builder.Finalize`)

The analyzer constructs the IR by driving `expr.Builder` (Braun-style on-the-fly SSA construction, with block params standing in for phi nodes). Once construction is complete it calls `Builder.Finalize` (see `expr/finalize.go`), which runs three intents in one combined pass:

1. **Trivial-param rewrite.** During construction, `tryRemoveTrivialParam` flags block params whose incoming args are all the same value, records the rename in `b.redirects`, and marks `BlockParam.dead = true` (the param stays in `block.Params` so sibling indices remain stable across cascades). `Finalize` transitively closes the redirect map.
2. **Dead-code elimination.** Pure instructions and block params whose result Ref has zero uses are dropped, cascading to fixed point. When a param is dropped, its slot is spliced from `block.Params` and from every incoming terminator's args list in lock-step (via a per-block `keep` mask). `IsPure` (in `expr/instruction.go`) enumerates the pure instruction kinds; block params are always pure. Constant-`none` items are stripped from `ContentResult` / `CodeJoin` joiners. `b.liveWrites` tracks every Ref that was passed to the user-level `Builder.WriteVar`, counting each as a phantom use — without this, a write-only assignment whose RHS errors would be silently dropped.
3. **Ref compaction.** Surviving Refs are renumbered into a dense `[0, NumRefs)` range. `Function.RefSpans` shrinks to match.

Everything is applied via a single `rename` closure (combining the trivial-param redirect and the dense remap) over one walk of the IR. Producers update their result via the `resultSetter` interface (implemented by `*instr` and `*BlockParam`); operands update via each kind's `RemapOperands(rename func(Ref) Ref)`, which for terminators also rewrites the args slices.

### Void vs Value-Producing Instructions

Two embed-bases distinguish instruction kinds:

- **`instr`** — for value-producing kinds. Carries a `result Ref` field and a `setResult` method.
- **`voidInstr`** — for side-effect-only kinds (`CallSet`, `FieldWrite`, `DiscardCheck`, `Warn`). `Result()` is hardcoded to `NoRef`; no result field, no `setResult`. The runtime never writes a `vals[]` slot for these.

The split is enforced by the type system: only `instr`-embedding kinds implement `resultSetter` (alongside `*BlockParam`), so passes that mutate result Refs (notably `Finalize`'s compaction) naturally skip void kinds. Void instructions are emitted via `Builder.emitVoid` (no Ref allocated) rather than `Builder.emit`. Error propagation through void instructions still works: the generic operand-error short-circuit at the top of `evalInst` fires before the case body, even when the result Ref is `NoRef`.

### Error Handling Through the Pipeline

Scanner errors (`KindError`) flow through the parser into the analyzer as `*syntax.Error` nodes. Key parser error methods:

- `p.expect(kind)` — creates error from current token, does NOT consume it
- `p.expected(msg)` — creates zero-width error; deduplicates if error already at position
- `p.expectClosing(open, kind)` — converts opening delimiter to "unclosed delimiter" error
- `asErrorNode()` — creates new error node from existing node (same span/text, different kind)

## Testing Conventions

Golden file tests live in `testdata/*.test` files with this format:

```
--- test-name ---
input here
│ expected output here
│ (each line prefixed with "│ ")
```

- **Parser tests** (`syntax/parser/testdata`): expected output is the full AST via `format.Format(node)` (`syntax/internal/format`)
- **Analyzer tests** (`syntax/analyzer/testdata`): expected output is the SSA dump via `expr.FormatModule`
- **Integration tests** (`markst_test.go`): the corpus in `testdata/<area>/*.test` — parsed, analyzed, evaluated, checked against inline diagnostic comments via `errcmp.Diff`, and (when there are no errors) compared against the formatted content tree
- **HTML tests** (`html/testdata/*.test`): same format, rendered HTML as the expectation; `html/extend_test.go` covers the `WithElement` hook API
- **Fuzzing**: `FuzzAnalyze` (root) runs source through parse and analysis, `FuzzParse` (`syntax/parser`) asserts that no input makes the parser panic or hang, and `FuzzRender` (`html`) asserts that rendering never panics and always balances its tags
- **Error tests**: write the input with its `// Error:` (or `// Warning:` / `// Hint:`) annotations and no expected output; cases with errors skip the content-tree comparison

Conventions that hold across all of them:

- A test name may carry a skip annotation: `--- name (skip: reason) ---`. Use it for cases that are known not to work yet; do not delete the case.
- Test files under `testdata/` are ported from the upstream Typst suite **1:1** — port the whole file, and mark cases markst does not support with `(skip: reason)` rather than omitting them.
- Tests that are markst's own, with no upstream counterpart, go in a sibling `*_extra.test` file (e.g. `array_extra.test`), never mixed into a ported file.
- Expected diagnostics are `// Error: <span> <message>` comments in the input, with `// Warning:` and `// Hint:` for the other kinds. A span is `<col>`, `<col>-<col>`, or `<line>:<col>` form; `errcmp.Diff()` compares them and renders mismatches as a unified diff.

### Key Test Packages

- `internal/testfile` — parses and updates golden test files
- `internal/errcmp` — extracts `// Error:` expectations from test input

## Adding Builtin Functions (e.g. `array.chunks`)

Four files are relevant:

1. **`testdata/<area>/<type>.test`** (e.g. `testdata/foundations/array.test`) — Golden files should already contain tests. Check that they exist and what they test, but do not edit them.

2. **`builtin/<type>.go`** — Two parts:
   - **Function descriptor** (var block): a `*value.Function` defining `Name`, `Positional` params (first is always `self` for methods), `Named` params with defaults, and `F` (the impl function).
   - **Implementation function**: signature is `func(*value.FunctionCallContext, []value.Value, value.NamedArgsWithDefaults) (value.Value, error)`. Access positional args via `args[0]`, `args[1]`, etc. Access named args via `named.Get(names.Foo)`, or `named.Lookup(names.Foo)` when it matters whether the caller set it.

3. **`internal/names/names.go`** — Add interned name handles for the method name and any new named parameters (e.g. `Chunks = name.Make("chunks")`, `Exact = name.Make("exact")`). Keep alphabetical order.

4. **`builtin/universe.go`** — Register the function in the `TypeFields` array under the appropriate type (e.g. `names.Chunks: ArrayChunks` under `types.Array`). Keep alphabetical order.

### Error Reporting

- `value.ArgErrorPosf(idx, msg)` — error pointing at positional param by **parameter index** (0=self, 1=first explicit arg, etc.). For method calls, `self` is pre-bound via `With()`, so the index is offset automatically.
- `value.ArgErrorNamedf(name, msg)` — error pointing at a named argument by its name handle.
- Errors for `self` (param 0) typically use the whole expression span (no match in call-site args).
