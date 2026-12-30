# Pinpoint Go Agent — Tracer, Span, and Annotation Contracts

The public API is deliberately thin: `Tracer` is a handle onto a mutable call
stack, and the recorders it hands back (`SpanRecorder`, `SpanEventRecorder`,
`Annotation`) are views onto whatever is currently on that stack. That makes
the API cheap, and it means the rules below are the caller's to keep. Breaking
one does not panic — the agent logs a warning and drops or degrades the trace,
which is much harder to notice.

Read this alongside [Custom Instrumentation](instrument.md), which shows the
happy path, and [Configuration](config.md) for the limits referenced here.

Every rule below is enforced (or detected) in the agent, so the "what happens
on misuse" notes describe real behavior, not hypotheticals.

---

## 1. A Tracer Tracks One Goroutine

`Tracer` instruments a **single call stack**. Its event stack is not a
concurrent structure that arbitrary goroutines may push and pop; sharing one
tracer across goroutines interleaves their events and corrupts the call stack.

```go
// DON'T: two goroutines pushing events onto one tracer
go func() { defer tracer.NewSpanEvent("worker").EndSpanEvent(); work() }()
```

Create a tracer per goroutine instead:

```go
// DO: each goroutine gets its own tracer
go func(t pinpoint.Tracer) {
    defer t.EndSpan() // required
    defer t.NewSpanEvent("worker").EndSpanEvent()
    work()
}(tracer.NewGoroutineTracer())
```

Or let the wrapper do it, which is the recommended form because it also ends
the span for you:

```go
f := tracer.WrapGoroutine("worker", func(ctx context.Context) { work(ctx) }, ctx)
go f()
```

**What happens on misuse:** the agent records the goroutine id the request
started on - for a goroutine tracer, that of its first `NewSpanEvent()` call -
and, on a call from a different goroutine, warns
`span is shared by more than one goroutine` (throttled) and **still records the
event**, so the shape of the trace does not depend on whether the check ran.
The check runs at every log level, so a concurrency mistake is visible in a
production log too. It is gated only on the goroutine id being readable; where
the agent cannot read it there is no detection and a shared tracer degrades
silently.

**A goroutine tracer has no span of its own on the wire.** It is sent as a
`PSpanChunk` of its request's transaction, which carries its span events and
its end point and nothing else. Two span-level writes are redirected so that
they still arrive: `Span().SetError()` is recorded on the goroutine's
`Goroutine Invocation` event, the first event of its chunk, and `SetLogging()`
marks the request's span, as long as that has not been sent yet. The rest -
`Annotations()`, `SetRpcName()`, `SetRemoteAddress()`, `SetAcceptorHost()`,
`SetServiceType()` - is accepted and never sent; record what the goroutine did
on its span events instead. `SetError()` and `SetFailure()` fail the
transaction either way (rule 9).

## 2. A Goroutine Tracer Needs an Active Span Event

`NewGoroutineTracer()` links the new call stack to the event that spawned it.
If no span event is on the stack there is nothing to link to.

```go
tracer := pinpoint.FromContext(r.Context())
// DON'T: no active event
go func(t pinpoint.Tracer) { ... }(tracer.NewGoroutineTracer())
```

```go
tracer := pinpoint.FromContext(r.Context())
defer tracer.NewSpanEvent("fanout").EndSpanEvent()
// DO: created under an active event
go func(t pinpoint.Tracer) { ... }(tracer.NewGoroutineTracer())
```

**What happens on misuse:** the agent warns `abnormal span - has no event` and
returns `NoopTracer()`. The goroutine runs correctly and records nothing.

## 3. End Exactly Once, and Record Before Ending

`Tracer.EndSpan()` finalizes the span, computes its elapsed time, enqueues its
final chunk and its URL statistics. Nothing recorded after it is sent.

```go
tracer := agent.NewSpanTracerWithReader("HTTP Server", r.URL.Path, pinpoint.HttpHeaderReader(r.Header))
defer tracer.EndSpan()          // exactly once, on every path

span := tracer.Span()
span.SetEndPoint(r.Host)        // record before EndSpan runs
span.Annotations().AppendInt(pinpoint.AnnotationHttpStatusCode, status)
```

`defer` is the only form that survives an early `return` or a panic. A second
call would double-count the response time, re-enqueue the URL stat and send a
second final chunk under the same span id, so the agent refuses it: it warns
`abnormal span - EndSpan already called` and returns.

For goroutine tracers the same rule applies to each tracer separately —
`WrapGoroutine()` is the exception, because the wrapper calls `EndSpan()` when
the wrapped function returns. Do not call it yourself on a wrapped tracer.

**What happens on misuse:** the late call is dropped, not applied. Every span
recorder setter — `SetError`, `SetFailure`, `SetServiceType`, `SetRpcName`,
`SetRemoteAddress`, `SetEndPoint`, `SetAcceptorHost`, `SetLogging` and
`Annotations` — and `Tracer.RecordUrlStat` return without writing once
`EndSpan()` has run, and warn `abnormal span - <setter> called after EndSpan` at debug level;
the span event setters do the same after `EndSpanEvent()`. The lifecycle
calls — `NewSpanEvent`, `EndSpanEvent`, `Inject`, `NewGoroutineTracer` and
`WrapGoroutine` — are dropped too: `NewSpanEvent`
returns the tracer without recording an event, `Inject` writes no headers and
the async constructors return a no-op tracer, with a throttled warning
`abnormal span - <call> called after EndSpan`. The span's final chunk is
already on its way to the collector by then, so there is nothing a late write
could reach.

## 4. End Span Events in Nesting (LIFO) Order

The event stack is a stack. `EndSpanEvent()` pops the innermost event, so
events must be closed in the reverse order they were opened.

```go
defer tracer.NewSpanEvent("outer").EndSpanEvent()
func() {
    defer tracer.NewSpanEvent("inner").EndSpanEvent()
    work()
}()
```

Pairing `NewSpanEvent` and `EndSpanEvent` in one `defer` statement makes
mis-nesting hard to write, and is why the examples in this documentation are
written that way.

**What happens on misuse:** events left open when `EndSpan()` runs are ended by
`EndSpan()` itself and still sent with the span; the agent warns
`abnormal span - N unclosed event(s) ended by EndSpan`. Their end time is when
`EndSpan()` ran, not when the work actually finished, so their durations are
wrong — but they are kept, because their sequence numbers were already handed
out and a span whose event sequence has holes makes the collector rebuild the
call tree against parents that never arrive. An extra `EndSpanEvent()` on an
empty stack pops nothing and warns `abnormal span - has no event`.

A mis-nested `EndSpanEvent()` — one meant for `outer` while `inner` is still
open — is **not detected**: the call takes no target, so the agent ends `inner`
with `outer`'s end time and the stack is one event deeper than the caller
thinks. The next `EndSpanEvent()` ends `outer` and the trace looks plausible
with the durations shifted by one event.

## 5. Recorders Are Views, Not Owned Objects

`Tracer.Span()` returns a recorder for the span; `Tracer.SpanEvent()` returns a
recorder for the **innermost currently active** event. Neither is a value to
hold on to: after the event ends, a retained `SpanEventRecorder` points at an
event that is already on its way to the collector, and every write through it
is dropped.

```go
// DON'T: the handle outlives the event it points at
se := tracer.SpanEvent()
tracer.EndSpanEvent()
se.SetError(err)               // too late; dropped
```

```go
// DO: fetch the recorder where it is used
tracer.NewSpanEvent("query")
tracer.SpanEvent().SetSQL(sql, args)
tracer.SpanEvent().SetError(err)
tracer.EndSpanEvent()
```

The same holds for `Annotation` handles from `Annotations()`. A handle taken
while the span or event was live keeps pointing at the real collector, so it
cannot be turned into a no-op after the fact the way `Annotations()` itself is
— instead the collector is **sealed** when its owner ends, and every later
`Append*` on the retained handle is dropped.

```go
// DON'T: the handle outlives the event it points at
a := tracer.SpanEvent().Annotations()
tracer.EndSpanEvent()
a.AppendString(key, value)     // sealed; dropped
```

**What happens on misuse:** with no active event, `SpanEvent()` warns
`abnormal span - has no event` and returns a no-op recorder, so calls on it are
silently dropped rather than crashing. A retained handle used past the end
warns `abnormal span - annotation <key> appended after end` at debug level.
The span is sealed at the very end of `EndSpan()`, after its final chunk is
enqueued and its URL stat read, so nothing recorded on time is lost.

## 6. Event Depth and Count Limits (Overflow)

Two limits bound the size of a single span:

| Limit | Option | Default | Meaning |
|---|---|---|---|
| depth | `Span.MaxCallStackDepth` | 64 | max nesting of concurrently open events; one level deeper than the value is still recorded (65 at the default) |
| sequence | `Span.MaxCallStackSequence` | 5000 | max total events in one span |

Both accept `-1` for unlimited; minimums are 2 and 4 respectively. Both are
[dynamic](config.md#dynamic-configuration).

Once either is exceeded the span **overflows**, and for the duration of the
overflow:

* `NewSpanEvent()` records nothing; it only counts the nesting so that the
  matching `EndSpanEvent()` unwinds correctly.
* `SpanEvent()` returns a no-op recorder, so annotations and SQL on the
  overflowed events are dropped; an error is not recorded on the event either,
  but it still marks the span failed (see the next bullet).
  `SetDestination()` is the one exception: the value is kept for `Inject()`
  (see below) and nothing else.
* `SpanEventRecorder.SetError()` records nothing on the event - no exception
  info, no annotation, no exception chain - but still marks the span failed
  under the exception cause (`PSpan.err`, URL stat, scatter), subject to
  `Span.IgnoreErrors` as usual.
  Overflow is a profiling limit, not a verdict on the transaction.
* `SpanRecorder.SetError()` is unaffected: the span level error is recorded as
  normal.
* `NewGoroutineTracer()` returns `NoopTracer()`.
* `Inject()` **still writes** the distributed tracing headers, `Pinpoint-Host`
  included. Overflow limits profiling detail; it is not a sampling decision.
  Dropping the headers would make the downstream node start a fresh
  transaction and cut the call chain, and dropping `Pinpoint-Host` would leave
  it unable to fill in `acceptorHost`, `endPoint` and `remoteAddr`. The
  transaction stays intact and only the caller-side event link is lost.

The span itself, its own annotations, and every event recorded before the
overflow are sent normally. The agent logs
`callStack maximum depth/sequence exceeded` at most **once per span**, and that
line is further throttled across spans to one per minute — a span that
overflows usually overflows thousands of times, an endpoint that overflows does
so on every request, and one line per event would be its own outage.

Overflow is a symptom, not a tuning knob: a request that legitimately makes
5000 traced calls is usually a loop that should record one event around the
loop rather than one per iteration.

## 7. Annotation Rules

* Keys are the `Annotation*` constants (see
  [Annotations](instrument.md#annotations)), or your own key registered in the
  Pinpoint web's annotation key list. Unknown keys are transmitted but render
  as a bare number.
* Pick the `Append*` method that matches the value shape. There is no implicit
  conversion, and a mismatched shape renders as an empty or garbled annotation
  in the UI.
* `AppendBytesStringString()` **copies** the byte slice, so the caller may
  reuse or mutate the buffer immediately after the call. Every other
  `Append*` method takes values.
* Annotations are recorded on whatever the recorder points at — the span, or
  the innermost active event. Rule 5 applies.
* Annotate before the span or event ends. Rule 3 applies: after the end,
  `Annotations()` returns a no-op collector and a handle taken before it is
  sealed, so the late annotation is dropped either way.
* `SpanEventRecorder.SetSQL("", args)` is ignored: an empty statement records
  no SQL annotation and does not count toward `SQL.ErrorCount`. The
  `database/sql` wrapper relies on this for `Begin`, `Commit` and `Rollback`
  events, which reach `SetSQL` with no statement.
* `SpanEventRecorder.SetSQL(sql, args)` bounds `args`, and only `args`. A
  caller that composes the bind value list itself gets it cut to roughly twice
  `SQL.MaxBindValueSize` — the room the agent's own driver wrappers need for
  the values they abbreviate and for their markers — with an
  `...(original byte length of args)` marker on the cut. At a
  `SQL.MaxBindValueSize` of 0 or less, where the wrappers record no bind
  values, `args` is dropped. The number in the marker is the
  length of the string passed in, not a bind value count and not one value's
  length, so it does not mean what the `...(n)` markers inside a list composed
  by the `database/sql` or pgx wrapper mean; those lists are within the bound
  by construction and are never cut here. `sql` itself is bounded elsewhere
  (the published text is cut at 64 KiB, and a statement past the 1 MiB
  normalization cap is not recorded at all), and the normalized
  parameters are never cut: a parameter list longer than 64 KiB is dropped as
  a whole, since a cut one would misplace every value after the cut, and the
  statement is recorded with its placeholders unfilled.

## 8. Keep Operation and Error Names Low-Cardinality

Operation names (`NewSpanTracer`, `NewSpanEvent`) and error names are interned:
the agent assigns each distinct string an id from a cache of 1024 entries and
sends the string to the collector as metadata (API metadata for an operation
name, string metadata for an error name). A name that varies per request keeps
evicting that cache, so every new value mints a new id and sends its metadata
again; that floods the collector's API list, which is also what makes the
Pinpoint UI's call tree unreadable.

```go
// DON'T: a distinct API entry per user
tracer.NewSpanEvent("getUser:" + userId)
```

```go
// DO: fixed name, variable data as an annotation
tracer.NewSpanEvent("getUser")
tracer.SpanEvent().Annotations().AppendString(pinpoint.AnnotationArgs0, userId)
```

The `rpcName` passed to `NewSpanTracer()` is not interned: it is the span's
own data, the request path as the Java agent records it, so a resolved path
(`/users/1234`) costs nothing there. The URL statistics are kept under a URL
string instead: pass `pphttp.CollectUrlStat` the routed **pattern**
(`/users/{id}`), not the resolved path, or every id becomes an entry of its
own. The framework plugins do this for you where the framework exposes the
pattern.

## 9. Error Recording

* `SpanRecorder.SetError(err, errorName...)` marks the transaction failed.
  `SpanEventRecorder.SetError(err, errorName...)` marks one event failed **and
  the transaction with it** (`PSpan.err`, the URL stat failed histogram and the
  scatter failure point); the optional name groups errors in the UI and is
  subject to rule 8.
* `PSpan.err` is a **bitmask of causes**, not a flag: `ErrorCategoryUnknown`
  (1), `ErrorCategoryException` (2), `ErrorCategoryHttpStatus` (4) and
  `ErrorCategorySql` (8), OR-ed together as they accumulate, so a request that
  threw and returned 5xx reports 6. Both `SetError` forms record the exception
  cause, a status in `Http.Server.StatusCodeErrors` records the http-status
  cause and the `SQL.ErrorCount` limit records the sql cause. Read a failure as
  `err != 0`, never `err == 1`. `Span.ErrorMark` and `Span.ErrorMarkExclude`
  decide which causes are allowed to fail a transaction at all; a disabled cause
  records nothing in `err`, in the URL statistics or in the scatter chart,
  while its annotation, exception info and SQL counting are unaffected.
* An error recorded on a goroutine or async tracer (`SetError`, `SetFailure`,
  an event `SetError`, the `SQL.ErrorCount` limit) fails the **root** span:
  an async span goes out as a `PSpanChunk`, which has no `err` field, so the
  flag is stored on the root. Only the flag moves: the error message and
  exception chain are sent with the event that recorded them - for a
  `Span().SetError()` on a goroutine tracer, its Goroutine Invocation event
  (rule 1). The root's final chunk
  goes out at the root's own `EndSpan()`, so a child that fails **after** the
  root ended is not reflected in `PSpan.err` or the URL stat. An **unsampled**
  transaction follows the same rule for the span-level calls only: a child's
  `Span().SetError()` or `Span().SetFailure()` lands on the root's URL stat. An
  event `SetError` and the `SQL.ErrorCount` limit record nothing on an
  unsampled transaction, root or child.
* A `nil` error is ignored by both, so the common
  `tracer.SpanEvent().SetError(err)` after a call needs no guard.
* `SetFailure(category...)` marks failure without an error message — the right
  call for an HTTP status that counts as an error but carries no Go `error`.
  The optional category is the cause recorded in `PSpan.err`, defaulting to
  `ErrorCategoryUnknown`; only the first one given is used.
* Call-stack capture (`Error.TraceCallStack`) and the exception chain apply to
  `SpanEventRecorder.SetError` only; `SpanRecorder.SetError` records the error
  name and message on the span without either. On a goroutine tracer,
  `Span().SetError()` is an event error on its Goroutine Invocation event
  (rule 1), so both apply there. The capture prefers the stack
  the error carries itself, i.e. errors implementing `StackTrace() errors.StackTrace`
  such as `github.com/pkg/errors` errors. An error without one — a plain
  `errors.New` — is recorded with up to `Error.CallStackDepth` frames (fewer
  when the call stack is shallower), starting at the `SetError` call site.
* `Cause()` and `Unwrap()` (`fmt.Errorf("%w")`) chains are walked to build
  the exception chain, bounded at 64 links so a self-referential or cyclic
  user error cannot hang the request goroutine. A multi-unwrap error
  (`errors.Join`, `Unwrap() []error`) contributes its **first element only**:
  the chain is a single line of causes. Every link is sent under one exception
  id, with `exceptionDepth` 0 for the recorded error and 1..n down the chain,
  `exceptionClassName` set to the `SetError` name or the error's Go type name
  (e.g. `errors.withStack`), and `startTime` set to the failed span event's
  start time.

## 10. No-op and Unsampled Tracers Are Deliberately Silent

Several situations hand back a tracer that records nothing. They are **not
interchangeable**: an *unsampled span* stands for a real transaction that lost
the sampling decision, while a *no-op tracer* stands for no transaction at all.

| Situation | Result | Kind |
|---|---|---|
| the transaction was not sampled | unsampled span; `IsSampled()` is false | unsampled |
| an inbound request arrived with `Pinpoint-Sampled: s0` | unsampled span | unsampled |
| the URL or method is excluded from tracking | `NoopTracer()` | no-op |
| no tracer in the context | `FromContext()` returns `NoopTracer()` | no-op |
| agent disabled, not yet created, or startup failed | `GetAgent()` returns `NoopAgent()`, whose tracers are no-ops | no-op |
| agent created, but the collector has not accepted it yet | `NewSpanTracer()` returns `NoopTracer()` ([Short-lived programs](getting_started.md#short-lived-programs)) | no-op |
| `NewSpanTracerWithReader()` given a `nil` reader | `NoopTracer()`; an empty reader starts a new transaction instead | no-op |

Every method on both is safe to call and does nothing, which is the point:
instrumentation code needs no `nil` checks and no sampling branches.

```go
// This is correct and complete; no guard is needed.
tracer := pinpoint.FromContext(ctx)
defer tracer.NewSpanEvent("query").EndSpanEvent()
```

### The two kinds differ on `Inject()`

`Pinpoint-Sampled: s0` is an instruction to the callee: *do not trace this
transaction*. Only a tracer that stands for a transaction may issue it.

| Kind | `Inject()` writes | Why |
|---|---|---|
| unsampled span | `Pinpoint-Sampled: s0` | the decision not to sample this transaction is real and must hold for the whole call tree, or the downstream node samples it back into existence |
| no-op tracer | **nothing** | there is no transaction and no decision; the callee is an entry point and stays free to start its own |

A call out of an excluded-URL handler, a batch job, or any code path whose
context never carried a tracer therefore looks to the callee exactly like a
call from an uninstrumented client, which is what it is. Suppressing tracing
across those services instead would be silent and hard to diagnose.

An async or goroutine tracer forked from an unsampled span inherits the
unsampled marker, so calls made from that goroutine keep propagating `s0`. One
forked from a no-op tracer stays a no-op.

### `Inject()` omits a header it has no value for

The header set is not fixed. `Inject()` writes a header only when it has
something to put in it:

| Header | Written when |
|---|---|
| `Pinpoint-TraceID`, `-SpanID`, `-pSpanID`, `-Flags`, `-pAppName`, `-pAppType` | always, on a sampled span |
| `Pinpoint-Sampled` | only by an unsampled span (`s0`) |
| `Pinpoint-pServiceName` | [`ServiceName`](config.md#servicename) is set (v4 only) |
| `Pinpoint-Host` | a destination was recorded on the event, or - while overflowed - on the span |
| `Pinpoint-pAppNamespace` | [`ClusterNamespace`](config.md#clusternamespace) is set |

An empty value is not a neutral one. A receiver configured with a cluster
namespace accepts a missing `Pinpoint-pAppNamespace` for backward
compatibility but rejects an empty one, and answers the mismatch by starting a
**new trace** - which cuts the call chain at that hop.

A `DistributedTracingContextWriter` must therefore not assume every header
arrives on every call. Writers that append (`metadata.AppendToOutgoingContext`
in the gRPC plugin) or that write into a fresh carrier need no care. A writer
handed a carrier that may already hold headers from an earlier injection must
**clear the `Pinpoint-` keys first** (`pinpoint.IsInjectedHeader` names them):
overwriting only what it is given leaves the omitted ones behind to be read as
this injection's own.

### A context already in the carrier

A client plugin that finds a trace context already in its carrier asks whose
it is (`pinpoint.IsInjectedBy`):

| Context in the carrier | What the plugin does |
|---|---|
| injected by this tracer's own span - an outer instrumented layer, a wrapper applied twice, a message re-sent by the request that sent it | records no event and writes nothing: that context travels alone |
| another span's - a proxy forwarding the headers its own caller sent, a relay copying a consumed record's headers | clears it and injects its own, recording the call |
| any, with a tracer that stands for no transaction | leaves it as it is: such a tracer injects nothing to replace it with |

Forwarded as it was, another span's context made the callee continue under
the span id the caller had handed the forwarding span: two spans of one
transaction shared it, and the forwarding call itself went unrecorded. The
http, gRPC, sarama and confluent-kafka plugins decide this way; the fasthttp
client clears its request's headers before every injection, since fasthttp
requests are reused.

### An inbound request continues a trace only with all three headers

`NewSpanTracerWithReader()` treats a request as a continuation of an existing
trace only when
**all three** of these are present, and the cluster namespace does not
contradict this agent's:

| Header | Requirement |
|---|---|
| `Pinpoint-TraceID` | present **and parseable** as `agentId^startTime^sequence` |
| `Pinpoint-SpanID` | present (any value, including an empty one) |
| `Pinpoint-pSpanID` | present (any value, including an empty one) |
| `Pinpoint-pAppNamespace` | when `ClusterNamespace` is set: absent, or equal to it |

Anything else starts a **new transaction**: a fresh transaction id, a fresh span
id, `parentSpanId = -1`, and none of the other inbound `Pinpoint-` headers read.

A [16-byte transaction id](instrument.md#16-byte-transaction-ids-v2)
(`<22 base64url characters>^2^0`) has the same three fields, so it parses and
is continued unchanged. The version in its second field is not checked: an id
of a later version is passed on too, instead of breaking the trace here.

The headers are read in this order:

1. `Pinpoint-Sampled: s0` -> tracing disabled for this request, before anything
   else is looked at
2. no `Pinpoint-TraceID` -> new trace
3. no `Pinpoint-SpanID` -> new trace
4. no `Pinpoint-pSpanID` -> new trace
5. `ClusterNamespace` set and `Pinpoint-pAppNamespace` present with another
   value -> new trace
6. otherwise -> continue, with `Pinpoint-Flags` defaulting to `0` when absent

A trace id on its own names a transaction but not a position inside it.
Continuing on it alone records a non-root span whose parent is in no trace, and
spends a continue-sampler slot - which `isContinueSampled()` grants every time
unless `Sampling.ContinueThroughput` is set - on a hop that does not exist. Header-stripping proxies, gateways and hand-rolled
clients produce exactly that shape.

The two span id headers are checked for **presence only**: a value that will
not parse still describes a hop, and neither starts a new transaction. An
unparseable `Pinpoint-SpanID` is replaced by a newly generated span id, with a
`malformed span id header` warning, and an unparseable `Pinpoint-pSpanID`
leaves the span with no parent (-1).

A header **present with an empty value** is present, so the trace continues
across a proxy that blanks `Pinpoint-SpanID` rather than dropping it. Presence
is the carrier's to report: `DistributedTracingContextReader.Get` returns
**`(string, bool)`**, the value and whether the carrier holds the key at all,
and `pinpoint.HttpHeaderReader` adapts a `net/http.Header`.

| Carrier | Presence from |
|---|---|
| `net/http.Header`, via `pinpoint.HttpHeaderReader` | the header map |
| gRPC metadata (`plugin/grpc`) | `metadata.ValueFromIncomingContext` |
| fasthttp request header (`plugin/fasthttp`, `plugin/fiber`, `plugin/fiberv3`) | `RequestHeader.PeekAll` |
| sarama record headers (`plugin/sarama-IBM`) | the header slice |
| kratos `transport.Header` (`plugin/kratos`, `plugin/kratosv3`) | `transport.Header.Values` |
| no reader at all (`NewSpanTracer`) | **nothing** - every key absent |

`Pinpoint-TraceID` does not follow this: it must **parse**, so a blank trace id
starts a new transaction even from a carrier that reports it as present: it
names no transaction to continue.

The same decision drives **both** the sampler choice and the context extraction
in `NewSpanTracerWithReader`, and the two cannot disagree: a request
routed through the continue sampler but extracted as a new transaction lets a
peer bypass the configured sampling rate.

### Statistics

Response times and URL statistics are collected for unsampled spans, which is
why `Http.UrlStat.Enable` gives useful numbers at low sampling rates. No-op
tracers collect nothing, so an excluded URL is absent from these statistics as
well as from traces.

`RecordUrlStat(UrlStatEntry)` may be called more than once on a span. The
`Url` is **first-wins**: once the span holds a non-empty `Url`, later calls
keep it and refresh only `Method`. An empty `Url` does not claim the slot, so a later real one still fills it. The entry is taken by
value, so the span never shares the caller's.

`IsSampled()` exists for the rare case where the instrumentation itself is
expensive - serializing a payload to annotate, for example. Use it to skip that
work, not to decide whether to trace.

## 11. Context Carries a Tracer, Not a Span

`NewContext()`/`FromContext()` move a `Tracer` across API boundaries. Because
of rule 1, a context holding a tracer must not be handed to another goroutine
as-is; put a goroutine tracer in a fresh context instead, or use
`WrapGoroutine()`, which does exactly that.

```go
// DO: a new context carrying this goroutine's own tracer
ctx := pinpoint.NewContext(context.Background(), tracer.NewGoroutineTracer())
```

`RequestWithTracerContext()` and `TracerFromRequestContext()` are the
`*http.Request` equivalents.

## 12. Agent Lifecycle

* The agent is a **process-global singleton**. A second `NewAgent()` call
  returns the existing agent together with `pinpoint.ErrAgentAlreadyCreated`,
  and closes the `Config` you passed if it is a different one. Test for it with
  `errors.Is`: the returned agent is the live one and keeps tracing, but the
  options of the `Config` you passed are not applied.
* `NewAgent()` returns `NoopAgent()` **and** an error when a required identity
  value is missing or invalid. The application keeps running untraced, so the
  returned error is the only signal — log it.
* With `Enable=false` and a valid identity, `NewAgent()` returns `NoopAgent()`
  and a `nil` error. That is not a failure. The identity is checked first, so
  a missing or invalid one returns an error even with `Enable=false`.
* `Shutdown()` stops the agent's goroutines; that agent never traces again.
  Tracers already in flight keep working as no-ops. To resume tracing, build a
  new agent with `NewAgent()` — no process restart needed. See
  [Troubleshooting](troubleshooting.md#stopping-and-resuming-the-agent).
* `GetAgent()` never returns `nil`; before creation it returns `NoopAgent()`.
  That is what makes `pinpoint.GetAgent().NewSpanTracer(...)` safe in library
  code that cannot know whether the application started an agent.
* `ReloadConfig(yaml)` applies a **complete** configuration to the running
  agent: the dynamic options take the YAML's values, one the YAML omits goes
  back to its config function value or default, and a flag, environment
  variable or `Config.Set()` value still wins. It never panics; the returned
  `ConfigReloadResult` says whether it was applied (`OK()`), why it was
  refused (`Status`, `Message`), and which non-dynamic options it could not
  apply (`RestartRequired`). A refused reload changes nothing. It is refused
  while a config file is configured (`ConfigFile`), even one that does not
  exist yet, since the file outranks YAML as it does at startup, and without a
  running agent. See
  [Reloading from YAML](config.md#reloading-from-yaml).

## 13. Server Metadata

* `WithServerInfo(info)` sets `PServerMetaData.serverInfo`, the same value as
  the `ServerInfo` config key. Empty means "not set" and sends the default
  `"Go Application"`.
* `WithServiceInfo(name, libs...)` **appends** one `PServiceInfo` entry. Call it
  once per group. The agent's own entry — the Go runtime and the build's module
  list — is always sent first; host entries follow in call order. There is no
  way to drop the agent's entry.
* Both are **startup-only**. The values are re-read on every agent information
  send, but there is no call that triggers a send: a change reaches the
  collector with the next `Collector.AgentInfo.RefreshInterval` cycle (24 hours
  by default) or never, when the refresh is disabled.
* Host strings are sanitized to valid UTF-8 like every other string the agent
  sends; a value with invalid bytes is sent with those bytes replaced, not
  rejected.
