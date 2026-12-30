# Custom Instrumentation

Go is instrumented at the source level. The [plugins](plugin_guide.md) cover
the popular frameworks and clients; this guide is the API underneath them, for
everything they do not cover. In Pinpoint, a transaction is a group of Spans,
one per node it passed through, and each Span records its function calls as
SpanEvents in a call-stack-like tree.

The API is thin and the rules it expects you to keep are not all obvious from
the signatures — a broken hand-written instrument almost always violates one of
them. Read [Tracer, Span, and Annotation Contracts](api_contracts.md)
alongside this guide; it is short, and it is what this document assumes.

## Span

Span represents a top-level operation in your application, such as an HTTP or RPC request.
To report a span, You can call Agent interface.

* **Agent.NewSpanTracer()** returns a span Tracer indicating the start of a transaction.
  A span is sampled according to a given sampling policy, and trace data is not collected if not sampled.

* **Agent.NewSpanTracerWithReader()** returns a span Tracer that continues a transaction passed from the previous node.
  A span is sampled according to a given sampling policy, and trace data is not collected if not sampled.
  Distributed tracing headers are extracted from the reader. If it carries none, a new transaction is started;
  a `nil` reader starts nothing and returns `NoopTracer()`.

A span is usually created in a server's request handler; for work that no request starts, see
[Jobs, consumers and workers](#jobs-consumers-and-workers).
The following is an example of creating a span from http server request handler:

``` go
func doHandle(w http.ResponseWriter, r *http.Request) {
    tracer := pinpoint.GetAgent().NewSpanTracerWithReader("HTTP Server", r.URL.Path, pinpoint.HttpHeaderReader(r.Header))
    defer tracer.EndSpan()

    span := tracer.Span()
    span.SetEndPoint(r.Host)
}
```

A span that records neither **SpanRecorder.SetEndPoint()** nor
**SpanRecorder.SetRemoteAddress()** is sent with `"UNKNOWN"` in both, so the
inbound node is labelled rather than blank in the UI.

You can instrument a single call stack of application and makes the result a single span using Tracer interface.
**Tracer.EndSpan()** must be called to complete a span and deliver it to the collector.

The SpanRecorder and Annotation interface allow trace data to be recorded in a Span.

## SpanEvent

SpanEvent represents an operation within a span, such as a database query, a request to another service, or function call.
To report a span event, call **Tracer.NewSpanEvent()**.
**Tracer.EndSpanEvent()** must be called to complete a span event.

The SpanEventRecorder and Annotation interface allow trace data to be recorded in a SpanEvent.

``` go
func doHandle(w http.ResponseWriter, r *http.Request) {
    tracer := pinpoint.GetAgent().NewSpanTracerWithReader("HTTP Server", r.URL.Path, pinpoint.HttpHeaderReader(r.Header))
    defer tracer.EndSpan()

    span := tracer.Span()
    span.SetEndPoint(r.Host)
    defer tracer.NewSpanEvent("doHandle").EndSpanEvent()
    
    func() {
        defer tracer.NewSpanEvent("func_1").EndSpanEvent()

        func() {
            defer tracer.NewSpanEvent("func_2").EndSpanEvent()
            time.Sleep(100 * time.Millisecond)
        }()
        time.Sleep(1 * time.Second)
    }()
}
```

The screenshot below is a pinpoint web screen showing the results of the above example.

![span](span.png) 

## Distributed tracing context

If the request came from another node traced by a Pinpoint Agent, then the transaction will already have a transaction context.
Most of these data are sent from the previous node, usually packed in the request message. 
Pinpoint Go Agent provides two functions below to read and write these data.

* **Agent.NewSpanTracerWithReader**(operation, rpcName string, reader DistributedTracingContextReader) creates a span
  that continues the transaction the reader's headers carry, or starts a new one when they carry none
  (a `nil` reader returns `NoopTracer()`).
  The reader's **Get**(key) returns the header value and whether the carrier holds the key at all;
  a span id header (`Pinpoint-SpanID`, `Pinpoint-pSpanID`) carried with an empty value is reported
  as present and still continues the trace, while `Pinpoint-TraceID` must parse.
  A `net/http.Header` is wrapped with **pinpoint.HttpHeaderReader**() to be used as a reader.
* **Tracer.Inject**(writer DistributedTracingContextWriter) injects distributed tracing headers to the writer.

If you request to another service and the next node is traceable, the transaction context must be propagated to the next node.
Tracer.Inject() is provided for this action.
The following is an example of instrumenting a http request to other node:

``` go
func externalRequest(tracer pinpoint.Tracer) int {
    req, err := http.NewRequest("GET", "http://localhost:9000/async_wrapper", nil)
    client := &http.Client{}

    tracer.NewSpanEvent("externalRequest")
    defer tracer.EndSpanEvent()

    se := tracer.SpanEvent()
    se.SetEndPoint(req.Host)
    se.SetDestination(req.Host)
    se.SetServiceType(pinpoint.ServiceTypeGoHttpClient)
    se.Annotations().AppendString(pinpoint.AnnotationHttpUrl, req.URL.String())
    // HttpHeaderWriter writes the headers without canonicalizing each key;
    // a bare req.Header works too, through Header.Set.
    tracer.Inject(pinpoint.HttpHeaderWriter(req.Header))

    resp, err := client.Do(req)
    // Record the error before touching resp: on an error resp is nil, and a
    // deferred resp.Body.Close() placed above this check panics.
    tracer.SpanEvent().SetError(err)
    if err != nil {
        return http.StatusInternalServerError
    }
    defer resp.Body.Close()

    return resp.StatusCode
}
```

[Full Example](/example/custom/custom.go)

The screenshot below is a pinpoint web screen showing the results of the above example.
It can be seen that the call stack of the [next node](/example/async/async.go) that receives the http request is displayed as one transaction.

![span](inject.png) 

## Context propagation
In many Go APIs, the first argument to functions and methods is often context.Context. 
Context provides a means of other request-scoped values across API boundaries and between processes. 
It is often used when a library interacts — directly or transitively — with remote servers, such as databases, APIs, and the like.
For information on the go context package, visit https://golang.org/pkg/context.

Pinpoint Go Agent also uses Context to propagate the Tracer across API boundaries.
Pinpoint Go Agent provides a function that adds a tracer to the Context,
and a function that imports a tracer from the Context, respectively.

* **NewContext()** adds a tracer to the Context. 
* **FromContext()** imports a tracer from the Context.

The following is an example of propagating Tracer to the sql driver using Context:

``` go
func tableCount(w http.ResponseWriter, r *http.Request) {
    // r.Context() already carries the request's tracer, which the driver
    // wrapper reads; rewrapping it in a fresh context would only drop the
    // request's cancellation and deadline.
    row := db.QueryRowContext(r.Context(), "SELECT count(*) from tables")
    var count int
    row.Scan(&count)

    fmt.Println("number of tables in information_schema", count)
}
```

Each web framework keeps the request's tracer somewhere else, and in some of
them the obvious `context.Context` value carries none; see
[Getting the tracer in a handler](plugin_guide.md#getting-the-tracer-in-a-handler).

## Instrument Goroutine

A tracer tracks a single call stack, so a goroutine needs its own: create one
with **Tracer.NewGoroutineTracer()** and pass it to the goroutine (as a
parameter, over a channel, or in a `context.Context`; it makes no difference).
The goroutine must call **Tracer.EndSpan()** on it when it is done.
See [contract 1](api_contracts.md#1-a-tracer-tracks-one-goroutine).

``` go
func outGoingRequest(ctx context.Context) {
    client := pphttp.WrapClient(nil)

    request, _ := http.NewRequest("GET", "https://github.com/pinpoint-apm/pinpoint-go-agent", nil)
    request = request.WithContext(ctx)

    resp, err := client.Do(request)
    if nil != err {
        log.Println(err.Error())
        return
    }
    defer resp.Body.Close()
    log.Println(resp.Body)
}

func asyncWithTracer(w http.ResponseWriter, r *http.Request) {
    tracer := pinpoint.FromContext(r.Context())
    wg := &sync.WaitGroup{}
    wg.Add(1)

    go func(asyncTracer pinpoint.Tracer) {
        defer wg.Done()

        defer asyncTracer.EndSpan() // must be called
        defer asyncTracer.NewSpanEvent("asyncWithTracer_goroutine").EndSpanEvent()

        ctx := pinpoint.NewContext(context.Background(), asyncTracer)
        outGoingRequest(ctx)
    }(tracer.NewGoroutineTracer())

    wg.Wait()
}
```

### Wrapper function
**Tracer.WrapGoroutine()** creates the goroutine tracer, passes it in the
context, and calls `EndSpan()` when the wrapped function returns. Just call the
wrapped function as a goroutine. This is the recommended form.

``` go
func asyncFunc(asyncCtx context.Context) {
    outGoingRequest(asyncCtx)
}

func asyncWithWrapper(w http.ResponseWriter, r *http.Request) {
    tracer := pinpoint.FromContext(r.Context())
    f := tracer.WrapGoroutine("asyncFunc", asyncFunc, context.Background())
    go f()
}
```

A goroutine tracer has no span of its own on the wire: its `Span().SetError()`
is recorded on its Goroutine Invocation event, its `SetFailure()` fails the
request's transaction, its `SetLogging()` marks the request's span and its end
point goes out with its events, but its other span-level writes - annotations,
rpc name, remote address, acceptor host - are never sent, so record those on
its span events. See
[contract 1](api_contracts.md#1-a-tracer-tracks-one-goroutine).

## Jobs, consumers and workers

Work that no request starts - a scheduled job, a queue consumer, a worker
pool - starts its own transaction, one per unit of work:

```go
func runReport(ctx context.Context) {
    tracer := pinpoint.GetAgent().NewSpanTracer("ReportJob", "/jobs/report")
    defer tracer.EndSpan()
    defer tracer.NewSpanEvent("runReport").EndSpanEvent()

    ctx = pinpoint.NewContext(ctx, tracer) // the plugins look for it here
    rows, err := db.QueryContext(ctx, reportQuery)
    ...
    f := tracer.WrapGoroutine("mailReport", mailReport, ctx)
    go f()
}
```

* **One span per run, message or item, never one per worker or process.** A
  span is sent only by its `EndSpan()`, and it counts as an active request
  until then. A long one also runs into the per-span limits: its 100th SQL
  statement marks it failed ([SQL.ErrorCount](config.md#sqlerrorcount)), and
  events past `Span.MaxCallStackSequence` (5000) are dropped.
* **Open an event before forking.** A span from `NewSpanTracer()` has none, and
  `NewGoroutineTracer()` called without one returns a no-op tracer, and
  `WrapGoroutine()` hands its goroutine one ([contract 2](api_contracts.md#2-a-goroutine-tracer-needs-an-active-span-event)).
* **A consumer continues the producer's transaction** with
  `NewSpanTracerWithReader()` over the message headers; for Kafka,
  `pinpoint.NewKafkaConsumerTracer()` does it the way the
  [Kafka plugins](plugin_guide.md#message-queues) do. A `nil` reader
  returns a no-op tracer, not a new transaction: use `NewSpanTracer()` when
  there is no carrier.
* **In a worker pool**, a job that comes from a request carries a goroutine
  tracer made on the request's goroutine, under an open event, and the worker
  ends it; a job with no request behind it gets a span of its own in the
  worker. Never hand a worker the request's own tracer, or a context holding
  it ([contract 11](api_contracts.md#11-context-carries-a-tracer-not-a-span)).
* Keep the rpc name fixed per kind of job, as for any span
  ([contract 8](api_contracts.md#8-keep-operation-and-error-names-low-cardinality)).

## Annotations

Annotations attach detail to a span or span event: the URL, the SQL, an
argument, a status code. Get an `Annotation` from the recorder you want to
annotate, and pick the `Append*` method matching the value shape.

```go
se := tracer.SpanEvent()
se.Annotations().AppendString(pinpoint.AnnotationHttpUrl, req.URL.String())
se.Annotations().AppendInt(pinpoint.AnnotationHttpStatusCode, int32(resp.StatusCode))
```

### Predefined annotation keys

| Constant | Key | Typical value |
|---|---|---|
| `AnnotationArgs0` | -1 | first argument of the traced call (string) |
| `AnnotationApi` | 12 | API description string |
| `AnnotationSqlId` | 20 | SQL id / normalized statement metadata |
| `AnnotationSqlUid` | 25 | SQL uid metadata (murmur3 x64 128 of the normalized SQL, h1 then h2 little-endian) |
| `AnnotationHttpUrl` | 40 | request URL |
| `AnnotationHttpParam` | 41 | query string |
| `AnnotationHttpCookie` | 45 | recorded cookies |
| `AnnotationHttpStatusCode` | 46 | response status |
| `AnnotationHttpRequestHeader` | 47 | recorded request headers |
| `AnnotationHttpResponseHeader` | 55 | recorded response headers |
| `AnnotationHttpProxyHeader` | 300 | proxy timing header |
| `AnnotationKafkaTopic` | 140 | topic |
| `AnnotationKafkaPartition` | 141 | partition |
| `AnnotationKafkaOffset` | 142 | offset |
| `AnnotationMongoJasonData` | 150 | command document |
| `AnnotationMongoCollectionInfo` | 151 | collection |
| `AnnotationEsDsl` | 173 | Elasticsearch query DSL |
| `AnnotationHbaseClientParams` | 320 | HBase operation parameters |

Custom keys are plain `int32` values. They are transmitted as-is, but only
render with a label if the key is registered in the Pinpoint web's annotation
key list; otherwise the UI shows the bare number.

Annotate before the span or event ends; a late append is dropped
([contract 5](api_contracts.md#5-recorders-are-views-not-owned-objects)). Prefer
an annotation over a variable operation name
([contract 7](api_contracts.md#7-annotation-rules)).

### What not to record

Annotations reach the collector as-is and are visible to everyone with access
to the Pinpoint UI. Do not annotate credentials, tokens, personal data or
whole request bodies. For SQL bind values there is a dedicated switch,
`SQL.TraceBindValue`; turn it off in environments where the parameters are
themselves sensitive.

## Error reporting

Marking a failure takes one call. `SpanRecorder.SetError()` fails the whole
transaction; `SpanEventRecorder.SetError()` fails one event and the
transaction it belongs to. Both take the same optional error name,
which groups errors in the UI and defaults to the error's Go type name:

```go
resp, err := client.Do(req)
tracer.SpanEvent().SetError(err)                       // no nil check needed
tracer.SpanEvent().SetError(err, "UpstreamCallError")  // named group
tracer.Span().SetError(err, "UpstreamCallError")       // same on the span
```

A `nil` error is ignored, so the unguarded form above is correct. For a failure
that carries no Go `error` — an HTTP status that counts as an error, say — use
`SpanRecorder.SetFailure()`. It takes an optional cause reported in the span's
`err` field (`pinpoint.ErrorCategoryHttpStatus`, for instance); with none given
the cause is `pinpoint.ErrorCategoryUnknown`. See
[Span.ErrorMark](config.md#spanerrormark) for what the causes are for.

### Call stacks

`Error.TraceCallStack` records a call stack for an error passed to a span
event's `SetError()` (a goroutine tracer's `Span().SetError()` included); the
span-level `SetError()` of a request records none. The agent reads the stack
**from the error value** and sends it whole, so this works with errors that
carry one — those implementing
`StackTrace() errors.StackTrace`, as `github.com/pkg/errors` errors do:

```go
if err != nil {
    return errors.Wrap(err, "load user")   // github.com/pkg/errors
}
```

An error that carries no stack — a plain `errors.New` — is recorded with up to
`Error.CallStackDepth` frames captured at the `SetError` call site; the depth
bounds only that captured stack. How the
`Cause()`/`Unwrap()` chain is walked into the exception chain is in
[contract 9](api_contracts.md#9-error-recording).

Stack capture and symbolization is the most expensive thing the agent does per
error, which is why it is off by default. Turn it on when you are diagnosing,
and keep the depth modest.

### Panics

A panic that unwinds through a deferred `EndSpanEvent()` is recorded on the
way: the innermost open event gets it as an error named `panic`, the span is
failed with it, and the panic goes on with its original value - the agent never
swallows one, so no `recover()` of your own is needed for the trace. The
plugins' server wrappers open such an event around every handler.

This needs `EndSpanEvent()` to be the deferred call itself:

```go
// DO: records a panic
defer tracer.NewSpanEvent("work").EndSpanEvent()
```

```go
// DON'T: the event ends as a success
tracer.NewSpanEvent("work")
defer func() { tracer.EndSpanEvent() }()
```

Called from inside a deferred closure, it cannot see the panic (Go's `recover`
works only in the deferred function itself). A span with no event open records
no panic: `EndSpan()` does not look for one.

## Sampling policy

Sampling is decided once, when the span is created, and applies to the whole
transaction. An unsampled transaction produces an unsampled span: your
instruments still run and record no trace data, but the span still feeds the
response-time and URL statistics, and `Inject()` writes `Pinpoint-Sampled: s0`
so the callees skip the transaction too. It is not the same as `NoopTracer()`;
see [contract 10](api_contracts.md#10-no-op-and-unsampled-tracers-are-deliberately-silent).

There are two samplers, chosen by `Sampling.Type`:

| Type | Option | Meaning |
|---|---|---|
| `COUNTER` | `Sampling.CounterRate` | sample 1 in N. `1` is 100%, `100` is 1%, `0` is off |
| `PERCENT` | `Sampling.PercentRate` | sample N% (0.01 – 100). `0`, or anything below `0.01`, is off |

On top of either, two optional throughput limits cap how many transactions per
second are sampled, which is what protects a collector under a traffic spike:

* `Sampling.NewThroughput` — new transactions started at this node.
* `Sampling.ContinueThroughput` — transactions continued from an upstream node.

Both default to 0 (unlimited). All of these options are
[dynamic](config.md#dynamic-configuration): you can lower the rate on a running
process by editing the config file.

An upstream node's sampling decision wins for continued transactions — that is
what keeps a distributed trace whole rather than half-sampled.

`Tracer.IsSampled()` exists for instrumentation that is itself expensive
(serializing a payload to annotate, for example). Use it to skip that work, not
to decide whether to trace:

```go
if tracer.IsSampled() {
    se.Annotations().AppendString(pinpoint.AnnotationArgs0, expensiveDump(v))
}
```

## Instrument a database call

For a `database/sql` driver, prefer wrapping the driver over hand-writing
events — that is what the SQL plugins do, in one call:

```go
import "github.com/pinpoint-apm/pinpoint-go-agent/v2"

var dbInfo = pinpoint.DBInfo{
    DBType:    pinpoint.ServiceTypeMysql,
    QueryType: pinpoint.ServiceTypeMysqlExecuteQuery,
    ParseDSN:  parseDSN, // fills in DBName and DBHost from the connection string
}

func init() {
    sql.Register("mydriver-pinpoint", pinpoint.WrapSQLDriver(mydriver.Driver{}, dbInfo))
}
```

`ParseDSN` is optional but worth writing: without a database name the events
carry no destination, so the database never appears as a node on the server
map, and the host is dropped with it.

The wrapper handles statement normalization, bind values, commit/rollback
events and query statistics, all governed by the `SQL.*`
[options](config.md#sqltracebindvalue). See any of the
[SQL plugins](plugin_guide.md#sql-databases) for a complete, short example.

For a non-`database/sql` backend, record it as a span event and set the fields
that make it render as a remote node in the UI:

```go
func fetch(ctx context.Context, key string) (string, error) {
    tracer := pinpoint.FromContext(ctx)
    defer tracer.NewSpanEvent("mystore.Get").EndSpanEvent()

    se := tracer.SpanEvent()
    se.SetServiceType(pinpoint.ServiceTypeRedis)  // the backend's service type
    se.SetDestination("my-store-cluster")         // logical name shown in the UI
    se.SetEndPoint("10.0.0.7:6379")               // address actually contacted

    v, err := store.Get(key)
    se.SetError(err)
    return v, err
}
```

`SetDestination()` is the node label on the server map, so keep it stable
(a cluster or logical database name), not per-connection. The end point is
sent only together with a destination: an event without one has no node, and
its end point is dropped. `Inject()` copies the destination into the end point
only when the event has none, so an end point you recorded is what the
collector receives.

### Recording a query after it ran

A client that reports a query once it has finished - a query observer, or a
hook handed the start and end times - records the event after the fact, as the
gocql plugin does. `pinpoint.NewDatabaseTracer()` opens the event from a
`DBInfo`: `QueryType` is its service type, `DBName` its destination and
`DBHost` its end point (`DBType` is not read). `SetSQL()` gives the statement
the normalization, SQL metadata and [SQL.ErrorCount](config.md#sqlerrorcount)
counting of the `database/sql` wrapper; its second argument is the bind values,
`pinpoint.BindValuesString(args)` to record them under `SQL.TraceBindValue` or
`""`. `FixDuration()` replaces the event's own timing with the measured one:

```go
var dbInfo = pinpoint.DBInfo{
    QueryType: pinpoint.ServiceTypeCassandraExecuteQuery,
    DBName:    "orders",   // destination: the node on the server map
    DBHost:    "10.0.0.7", // end point
}

// q is what the client hands its observer: statement, arguments, error, times.
func (o *observer) ObserveQuery(ctx context.Context, q QueryEvent) {
    tracer := pinpoint.NewDatabaseTracer(ctx, "mydb.query", &dbInfo)
    defer tracer.EndSpanEvent()

    se := tracer.SpanEvent()
    se.SetSQL(q.Statement, pinpoint.BindValuesString(q.Args))
    se.SetError(q.Err)
    se.FixDuration(q.Start, q.End)
}
```

The callback records on the tracer of the context it is given, so it must run
on that tracer's goroutine. A library that may call it from a goroutine of its
own is checked with `pinpoint.OnTracerGoroutine(tracer)`; when that is false,
record on `tracer.NewGoroutineTracer()` instead
([contract 1](api_contracts.md#1-a-tracer-tracks-one-goroutine)).

## Instrument an HTTP server by hand

The [http plugin](plugin_guide.md#http-servers-and-web-frameworks) covers
`net/http` and every supported framework. Reach for these helpers when you have
a server the plugins do not cover, and you want the same recording behavior —
header/cookie recording, status handling, URL and method filters — without
re-implementing it:

```go
import (
    "github.com/pinpoint-apm/pinpoint-go-agent/v2"
    pphttp "github.com/pinpoint-apm/pinpoint-go-agent/plugin/http/v2"
)

func handle(w http.ResponseWriter, r *http.Request) {
    tracer := pphttp.NewHttpServerTracer(r, "MyServer")
    defer tracer.EndSpan()

    status := http.StatusOK
    w = pphttp.WrapResponseWriter(w, &status)
    defer func() { pphttp.RecordHttpServerResponse(tracer, status, w.Header()) }()

    next(w, pinpoint.RequestWithTracerContext(r, tracer))
}
```

`NewHttpServerTracer()` extracts the incoming trace context and records the
request; `WrapResponseWriter()` captures the status the handler actually wrote;
`RecordHttpServerResponse()` records the status and response headers.
`RequestWithTracerContext()` hands the tracer to `next`, which gets it back with
`pinpoint.FromContext(r.Context())`. Do not skip the response recording for an
unsampled request: `RecordHttpServerResponse()` still fails the URL statistics
on an error status there, and does nothing more.
`NewHttpServerTracerWithReader()` is the variant for a non-`net/http` carrier.

For an outgoing call:

```go
tracer := pphttp.NewHttpClientTracer(pinpoint.FromContext(ctx), "myclient.Do", req)
resp, err := client.Do(req)
pphttp.EndHttpClientTracer(tracer, resp, err)
```

`NewHttpClientTracer()` injects the tracing headers into `req`, so the
downstream node continues the transaction.

### URL statistics

URL statistics aggregate per-URL throughput and latency independently of
sampling — they are collected for unsampled transactions too, which makes them
the useful signal at low sampling rates. Enable `Http.UrlStat.Enable`; which
plugin entry points then collect them, and under which key, is in
[URL statistics](plugin_guide.md#url-statistics). In a hand-written server,
report the **routed pattern**:

```go
pphttp.CollectUrlStat(tracer, "/users/{id}", r.Method)
```

Passing the resolved path instead would create one entry per id and exhaust
`Http.UrlStat.LimitSize`.

The URL is first-wins ([contract 10](api_contracts.md#statistics)).

## Service types

`SetServiceType()` decides how a span or event renders in the UI. The commonly
useful constants:

| Constant | Value | Use |
|---|---|---|
| `ServiceTypeGoApp` | 1800 | the application itself (default `ApplicationType`) |
| `ServiceTypeGoFunction` | 1801 | an internal function call |
| `ServiceTypeGoHttpClient` | 9401 | outgoing HTTP request |
| `ServiceTypeAsync` | 100 | goroutine / async continuation |
| `ServiceTypeGrpc` / `ServiceTypeGrpcServer` | 9160 / 1130 | gRPC client / server |
| `ServiceTypeMysql` / `...ExecuteQuery` | 2100 / 2101 | MySQL connection / query |
| `ServiceTypeMssql` / `...ExecuteQuery` | 2200 / 2201 | SQL Server |
| `ServiceTypeOracle` / `...ExecuteQuery` | 2300 / 2301 | Oracle |
| `ServiceTypePgSql` / `...ExecuteQuery` | 2500 / 2501 | PostgreSQL |
| `ServiceTypeCassandraExecuteQuery` | 2601 | Cassandra query |
| `ServiceTypeMongo` / `ServiceTypeMongoExecuteQuery` | 2650 / 2651 | MongoDB |
| `ServiceTypeRedis` | 8203 | Redis |
| `ServiceTypeMemcached` | 8050 | Memcached |
| `ServiceTypeKafkaClient` | 8660 | Kafka |
| `ServiceTypeHbaseClient` | 8800 | HBase |
| `ServiceTypeGoElastic` | 9204 | Elasticsearch |

## Correlating your logs

`LogTransactionIdKey` (`PtxId`) and `LogSpanIdKey` (`PspanId`) are the field
names for a span's ids in your application logs; Pinpoint Web's log link, once
configured, opens your log page with these two values. `PtxId` is
`tracer.TransactionId().String()` (`agentId^agentStartTime^sequence`, or a
[16-byte id](#16-byte-transaction-ids-v2)) and
`PspanId` is `tracer.SpanId()`. The
[slog, logrus and zap plugins](plugin_guide.md#logging-integration) set them
for you. With any other logging library, add them yourself, for a sampled
tracer only, and mark the span so the UI knows a log line exists for it:

```go
if tracer.IsSampled() {
    tracer.Span().SetLogging(pinpoint.Logged)
    log.Printf("order placed %s=%s %s=%d",
        pinpoint.LogTransactionIdKey, tracer.TransactionId(),
        pinpoint.LogSpanIdKey, tracer.SpanId())
}
```

An unsampled or no-op tracer has no transaction to link to: its
`TransactionId()` is the placeholder `Noop^0^0` on every request. `PspanId` is
a signed 64-bit integer over its whole range, so store it as a 64-bit integer
or a string; a tool that keeps numbers as doubles rounds it. A goroutine
tracer carries its request's ids, and its `SetLogging()` marks the request's
span, as long as the request has not ended
([contract 1](api_contracts.md#1-a-tracer-tracks-one-goroutine)).

### 16-byte transaction ids (V2)

This agent creates `agentId^agentStartTime^sequence` ids, or 16-byte ones with
[`TraceId.Version`](config.md#traceidversion) 2. Either way, a request can
arrive with a 16-byte transaction id that another Pinpoint agent created, and
the agent continues it and passes it on as it came. It has the same three
fields, with other contents:

```
AAECAwQFBgcICQoLDA0ODw^2^0
```

| Field of `TransactionId` | V1 | V2 |
|---|---|---|
| `AgentId` | id of the agent that started the transaction | the 16 bytes in base64url, 22 characters |
| `StartTime` | start time of that agent, in epoch milliseconds | the version, `2` (1 to 255 are reserved for versions) |
| `Sequence` | sequence number | `0` |

- Do not read the agent or its start time out of a transaction id, nor split
  the logged id by `^` for them, without checking `StartTime` first.
- Pinpoint Web shows a V2 id as 32 hex characters
  (`000102030405060708090a0b0c0d0e0f` for the one above), while `PtxId` in
  your log keeps the form above. Pinpoint Web finds the transaction by either.
- The collector and web need V2 support, which is planned for Pinpoint 4.1.0
  ([pinpoint-apm/pinpoint#14955](https://github.com/pinpoint-apm/pinpoint/issues/14955)).
  An older collector stores the spans as those of a V1 id.

## Testing instrumented code

A unit test needs no agent. Until `NewAgent()` runs, `GetAgent()` is
`NoopAgent()` and `FromContext()` returns `NoopTracer()`, so every wrapper
passes through and every recording call does nothing.

To assert what your code records, start an offline agent with
`NewTestAgent()`. It traces at once, connects to nothing and drops what it
would send, and an identity it cannot validate - no `ServiceName`, say - falls
back to a v3 one instead of failing. It replaces the global agent, so shut it
down when the test ends and do not run such tests in parallel. `SpanJSON()`
renders what a tracer recorded on its span:

```go
func TestCheckout(t *testing.T) {
    cfg, err := pinpoint.NewConfig(pinpoint.WithAppName("test"))
    if err != nil {
        t.Fatal(err)
    }
    agent, err := pinpoint.NewTestAgent(cfg)
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(agent.Shutdown)

    tracer := agent.NewSpanTracer("checkout", "/checkout")
    checkout(pinpoint.NewContext(context.Background(), tracer))
    tracer.EndSpan()

    var span struct{ Err int32 }
    if err := json.Unmarshal(pinpoint.SpanJSON(tracer), &span); err != nil {
        t.Fatal(err)
    }
    if span.Err != 0 {
        t.Errorf("transaction failed: %s", pinpoint.SpanJSON(tracer))
    }
}
```

The JSON holds `RpcName`, `EndPoint`, `RemoteAddr`, `Err` (the cause bitmask
of [contract 9](api_contracts.md#9-error-recording)) and `Annotations`
(`{"key":46,"value":{"Field":{"IntValue":500}}}`); a no-op or unsampled tracer
renders `{}`. Span events are not in it. To assert on the events your code
opens, hand it a tracer of your own that embeds `pinpoint.NoopTracer()` and
overrides `NewSpanEvent`, `SpanEvent` and `EndSpanEvent`.

## Checklist for a new instrumentation

Before shipping a hand-written instrument:

- [ ] Every `NewSpanEvent()` is paired with `EndSpanEvent()` in a single
      `defer`, so an early return or panic cannot leave it open.
- [ ] `EndSpan()` runs exactly once, via `defer`, on every path.
- [ ] Operation names are fixed strings; per-request values are annotations.
- [ ] A root span's `rpcName` is the request path; URL statistics get the
      routed pattern (`CollectUrlStat`), not the resolved path.
- [ ] Goroutines get their own tracer (`WrapGoroutine()` or
      `NewGoroutineTracer()`), never a shared one.
- [ ] Outbound calls `Inject()` (directly, or via a client wrapper) and receive
      the tracer through a context.
- [ ] Errors are recorded with `SetError()`; a `nil` error needs no guard.
- [ ] Remote calls set service type, destination and endpoint.
- [ ] No credentials or personal data in annotations.
- [ ] Verified once with `PINPOINT_GO_LOG_LEVEL=debug`, with no `src=span`
      warnings — the `called after EndSpan` warnings for setters are logged
      only at that level (the lifecycle ones are throttled warnings).
