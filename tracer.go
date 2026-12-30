// Package pinpoint provides the APIs to instrument Go applications for Pinpoint (https://github.com/pinpoint-apm/pinpoint).
//
// This package enables you to monitor Go applications using Pinpoint.
// Go applications must be instrumented manually at the source code level.
// Developers can instrument Go applications using the APIs provided in this package.
// It has support for instrumenting Go’s built-in http package, database/sql drivers
// and plug-ins for popular frameworks and toolkits (like Gin and gRPC, ...).
//
// In Pinpoint, a transaction consists of a group of Spans.
// Each span represents a trace of a single logical node where the transaction has gone through.
// A span records important function invocations and their related data(arguments, return value, etc.)
// before encapsulating them as SpanEvents in a call stack like representation.
// The span itself and each of its SpanEvents represents a function invocation.
// Find out more about the concept of Pinpoint at the links below:
//   - https://pinpoint-apm.gitbook.io/pinpoint/documents/plugin-dev-guide
//   - https://pinpoint-apm.gitbook.io/pinpoint/want-a-quick-tour/techdetail
package pinpoint

import (
	"context"
	"encoding/json"
	"iter"
	"maps"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"
)

// Agent instruments an application and makes spans and manages it.
type Agent interface {
	// NewSpanTracer returns a span Tracer indicating the start of a transaction.
	// A span is generated according to a given sampling policy, and trace data is not collected if not sampled.
	NewSpanTracer(operation string, rpcName string) Tracer

	// NewSpanTracerWithReader returns a span Tracer that continues a transaction passed from the previous node.
	// A span is generated according to a given sampling policy, and trace data is not collected if not sampled.
	// Distributed tracing headers are extracted from the reader. If it is empty, new transaction is started.
	NewSpanTracerWithReader(operation string, rpcName string, reader DistributedTracingContextReader) Tracer

	// Enable returns whether the agent is in an operational state.
	Enable() bool

	// Config returns the configuration associated with the agent.
	Config() *Config

	// Shutdown stops all related goroutines managing this agent.
	// After Shutdown is called, the agent will never collect tracing data again.
	//
	// Shutdown is the only path that sends the last data out. If it never
	// runs - the process is killed by a signal such as SIGTERM, or exits via
	// os.Exit, neither of which runs deferred functions - the spans still in
	// the span queue are never sent, and the collector never learns the
	// agent's end time, so the web UI keeps listing the agent as alive.
	// ShutdownOnSignal is the opt-in way to run it on a signal; nothing can
	// run it on os.Exit.
	//
	// Shutdown returns within milliseconds against a reachable collector, and
	// within about six seconds at worst: up to three waiting for a config
	// file reload callback in progress, then up to three draining the
	// workers; whatever is still queued after that may be lost.
	Shutdown()
}

// Tracer instruments a single call stack of application and makes the result a single span.
type Tracer interface {
	// NewSpanEvent returns a span event.
	NewSpanEvent(operationName string) Tracer

	// NewGoroutineTracer returns a tracer that tracks the call stack of a goroutine.
	NewGoroutineTracer() Tracer

	// WrapGoroutine generates a tracer that tracks a given goroutine and passes it in context.
	WrapGoroutine(goroutineName string, goroutine func(context.Context), ctx context.Context) func()

	// EndSpan completes the span and transmits it to the collector.
	// Sending a span is handled by a separate goroutine.
	EndSpan()

	// EndSpanEvent completes the span event.
	EndSpanEvent()

	// Inject injects distributed tracing headers to the writer.
	Inject(writer DistributedTracingContextWriter)

	// TransactionId returns the ID of the transaction containing the span.
	TransactionId() TransactionId

	// SpanId returns the ID of the span.
	SpanId() int64

	Span() SpanRecorder
	SpanEvent() SpanEventRecorder

	// IsSampled returns whether the span has been sampled.
	IsSampled() bool

	// RecordUrlStat records the span's URL statistics entry. Once a span holds
	// a real Url, later calls keep it and refresh only the Method; an empty Url
	// counts as "not recorded yet". The entry is taken by value: a pointer
	// through this interface would escape and cost an allocation per request.
	RecordUrlStat(stat UrlStatEntry)
}

// SpanJSON renders what the tracer has recorded on its span as JSON - the rpc
// name, the end point, the remote address, the error mask and the annotations -
// for tests and debugging; it is not what the collector receives. A tracer that
// records nothing, the noop tracer included, renders as "{}". A nested view
// (NestedTracer) renders the span it is a view of.
func SpanJSON(tracer Tracer) []byte {
	if n, ok := tracer.(nestedTracer); ok {
		tracer = n.Tracer
	}
	s, ok := tracer.(*span)
	if !ok {
		return []byte("{}")
	}
	b, _ := json.Marshal(map[string]any{
		"RpcName":     s.rpcName,
		"EndPoint":    s.endPoint,
		"RemoteAddr":  s.remoteAddr,
		"Err":         s.err.Load(),
		"Annotations": s.annotations.getList(),
	})
	return b
}

// ErrorCategory is the cause that failed a transaction, carried as one bit of
// PSpan.err. The bit values are a wire contract, not an internal detail: the
// collector reads them to tell an exception apart from a failing HTTP status,
// so they must never be renumbered.
//
// The causes accumulate, so a request that threw and returned 5xx reports both.
// Span.ErrorMark and Span.ErrorMarkExclude decide which categories are allowed
// to fail a transaction at all.
type ErrorCategory int32

const (
	// ErrorCategoryUnknown is a failure with no cause attached: what SetFailure
	// records when its caller names no category. It is always enabled, whatever
	// Span.ErrorMark and Span.ErrorMarkExclude say.
	ErrorCategoryUnknown ErrorCategory = 1 << 0

	// ErrorCategoryException is an error recorded through SetError, on the
	// span or on any of its events.
	ErrorCategoryException ErrorCategory = 1 << 1

	// ErrorCategoryHttpStatus is a response status the operator counts as a
	// failure (Http.Server.StatusCodeErrors).
	ErrorCategoryHttpStatus ErrorCategory = 1 << 2

	// ErrorCategorySql is the SQL.ErrorCount limit: a transaction that ran
	// that many statements.
	ErrorCategorySql ErrorCategory = 1 << 3
)

// SpanRecorder records the collected data in the fields of Span.
type SpanRecorder interface {
	// SetServiceType sets the type of service.
	SetServiceType(typ int32)

	// SetError Record an error and indicate that operation has failed.
	// The optional errorName names the error group in the UI, defaulting to
	// the error's Go type name.
	SetError(e error, errorName ...string)

	// SetFailure indicate that operation has failed.
	// The optional category names the cause reported in PSpan.err, defaulting
	// to ErrorCategoryUnknown; only the first one given is used.
	SetFailure(category ...ErrorCategory)

	// SetRpcName sets the name of RPC.
	// This value is displayed as the path of the span on the pinpoint web screen.
	SetRpcName(rpc string)

	// SetRemoteAddress sets the remote address.
	SetRemoteAddress(remoteAddress string)

	// SetEndPoint sets the end point of RPC.
	SetEndPoint(endPoint string)

	// SetAcceptorHost sets the host of acceptor.
	SetAcceptorHost(host string)

	// SetLogging sets whether the Span has been logged.
	SetLogging(logInfo int32)

	// Annotations returns annotations that the Span holds.
	Annotations() Annotation
}

// SpanEventRecorder records the collected data in the fields of SpanEvent.
type SpanEventRecorder interface {
	// SetServiceType sets the type of service.
	SetServiceType(typ int32)

	// SetDestination sets the destination of operation.
	SetDestination(id string)

	// SetEndPoint sets the end point of operation.
	SetEndPoint(endPoint string)

	// SetError Record an error and indicate that operation has failed.
	SetError(e error, errorName ...string)

	// SetSQL records the SQL string and bind variables.
	SetSQL(sql string, args string)

	// Annotations returns annotations that the SpanEvent holds.
	Annotations() Annotation

	// FixDuration fixes the elapsed time of operation.
	FixDuration(start time.Time, end time.Time)
}

// Annotation is a key-value pair and used to annotate Span and SpanEvent with more information.
type Annotation interface {
	// AppendInt records an integer value to annotation.
	AppendInt(key int32, i int32)

	// AppendLong records a long value to annotation.
	AppendLong(key int32, l int64)

	// AppendString records a string value to annotation.
	AppendString(key int32, s string)

	// AppendStringString records two string values to annotation.
	AppendStringString(key int32, s1 string, s2 string)

	// AppendIntStringString records an integer value and two string values to annotation.
	AppendIntStringString(key int32, i int32, s1 string, s2 string)

	// AppendBytesStringString records a copy of an array of byte and two string values to annotation.
	AppendBytesStringString(key int32, b []byte, s1 string, s2 string)

	// AppendLongIntIntByteByteString records a long integer value, two integer value, two byte value and a string value to annotation.
	AppendLongIntIntByteByteString(key int32, l int64, i1 int32, i2 int32, b1 int32, b2 int32, s string)
}

// DistributedTracingContextReader reads distributed tracing headers from carrier.
type DistributedTracingContextReader interface {
	// Get returns the value of a given key from carrier, and whether the
	// carrier holds the key at all.
	//
	// The two are separate answers: a header held with an empty value returns
	// ("", true), and one the carrier does not hold returns ("", false). Trace
	// continuation depends on the difference - a proxy that blanks
	// Pinpoint-SpanID instead of dropping it still describes a hop, and the
	// trace must not split there. A carrier over a source that cannot tell the
	// two apart reports a value it has as present and an empty one as absent
	// (v, v != ""). See doc/api_contracts.md.
	Get(key string) (string, bool)
}

// HttpHeaderReader adapts a net/http.Header to
// DistributedTracingContextReader. A stdlib type cannot carry the two-result
// Get the interface asks for, and net/http.Header is what a server hands over
// as the inbound carrier, so wrap it here:
//
//	tracer := pinpoint.GetAgent().NewSpanTracerWithReader(
//		"HTTP Server", req.URL.Path, pinpoint.HttpHeaderReader(req.Header))
//
// The http plugin does this for you (NewHttpServerTracer). Presence comes from
// the header map, so a header the client sent empty is reported as present.
func HttpHeaderReader(h http.Header) DistributedTracingContextReader {
	return httpHeaderReader(h)
}

type httpHeaderReader http.Header

func (r httpHeaderReader) Get(key string) (string, bool) {
	// Keys are stored canonicalized, as net/http.Header.Get looks them up.
	if v := r[canonicalHeaderKey(key)]; len(v) > 0 {
		return v[0], true
	}
	return "", false
}

// HttpHeaderWriter adapts a net/http.Header to DistributedTracingContextWriter
// for Inject. Header.Set would do, but seven of the ten Pinpoint header names
// are not in textproto canonical form and Set canonicalizes its key on every
// call, allocating twice per header; this writer stores under the same
// canonical key without that work, so Header.Get still finds every value.
func HttpHeaderWriter(h http.Header) DistributedTracingContextWriter {
	return &httpHeaderWriter{h: h}
}

// httpHeaderWriter carves the one-element value slices out of vals: Inject
// writes six headers always and up to three more (the service name, the
// cluster namespace and Pinpoint-Host), and a []string{value} per header was
// seven of the nine allocations of an Inject. The slices are capped at one
// element, so a later Header.Add on a key reallocates instead of writing into
// the neighbour's slot. A ninth header, written only when all three optional
// ones are, gets a slice of its own.
type httpHeaderWriter struct {
	h    http.Header
	n    int
	vals [8]string
}

func (w *httpHeaderWriter) Set(key string, value string) {
	// A hand-built &http.Request{} has a nil Header, which http.Client fills in
	// only when it sends the request: Inject before that wrote into a nil map
	// and panicked on the request goroutine, where Header.Set does the same.
	// Nothing is written, as Inject does for a nil writer.
	if w.h == nil {
		return
	}
	if w.n < len(w.vals) {
		w.vals[w.n] = value
		w.h[canonicalHeaderKey(key)] = w.vals[w.n : w.n+1 : w.n+1]
		w.n++
		return
	}
	w.h[canonicalHeaderKey(key)] = []string{value}
}

// canonicalHeaderKeys holds the Pinpoint header names in canonical form,
// computed once: CanonicalMIMEHeaderKey takes an allocating slow path for a
// name that is not already canonical, and most of these are not
// ("Pinpoint-TraceID", "Pinpoint-pSpanID"). Same idea as the gRPC plugin's
// pre-lowered keys and pphttp's pre-canonicalized proxy header names.
var canonicalHeaderKeys = func() map[string]string {
	m := make(map[string]string)
	for _, k := range injectedHeaders {
		m[k] = textproto.CanonicalMIMEHeaderKey(k)
	}
	return m
}()

// injectedHeaders are the headers Inject may write.
var injectedHeaders = [...]string{
	HeaderTraceId, HeaderSpanId, HeaderParentSpanId, HeaderSampled, HeaderFlags,
	HeaderParentApplicationName, HeaderParentApplicationType,
	HeaderParentApplicationNamespace, HeaderParentServiceName, HeaderHost,
}

func canonicalHeaderKey(key string) string {
	if c, ok := canonicalHeaderKeys[key]; ok {
		return c
	}
	return textproto.CanonicalMIMEHeaderKey(key)
}

// DistributedTracingContextWriter writes distributed tracing headers to carrier.
type DistributedTracingContextWriter interface {
	// Set sets a given key-value pair to carrier.
	Set(key string, value string)
}

// Keys of the distributed tracing headers.
const (
	HeaderTraceId                    = "Pinpoint-TraceID"
	HeaderSpanId                     = "Pinpoint-SpanID"
	HeaderParentSpanId               = "Pinpoint-pSpanID"
	HeaderSampled                    = "Pinpoint-Sampled"
	HeaderFlags                      = "Pinpoint-Flags"
	HeaderParentApplicationName      = "Pinpoint-pAppName"
	HeaderParentApplicationType      = "Pinpoint-pAppType"
	HeaderParentApplicationNamespace = "Pinpoint-pAppNamespace"
	HeaderParentServiceName          = "Pinpoint-pServiceName"
	HeaderHost                       = "Pinpoint-Host"
)

// TransactionId represents that different RPCs are associated with each other as a single transaction.
//
// An id this agent creates is made of its agent id, its start time in epoch
// milliseconds and a sequence. With TraceId.Version 2, or from a caller, it is
// a 16-byte id (V2) in the same three fields instead: AgentId is then the 16
// bytes in base64url, StartTime the version, 2, and Sequence 0. A StartTime of
// 1 to 255 is always a version.
type TransactionId struct {
	AgentId   string
	StartTime int64
	Sequence  int64
}

// String returns transaction id string.
func (tid TransactionId) String() string {
	// Assembled by hand rather than with fmt.Sprintf: Inject formats a trace id
	// for every outbound request, and the reflection-based formatter boxes both
	// integers on the way. The numeric half is rendered into a stack array
	// first so the builder can be grown to the exact final length, leaving the
	// returned string as the only allocation.
	var num [48]byte // two int64s at their 20-char widest, plus the separator
	n := strconv.AppendInt(num[:0], tid.StartTime, 10)
	n = append(n, '^')
	n = strconv.AppendInt(n, tid.Sequence, 10)

	var b strings.Builder
	b.Grow(len(tid.AgentId) + 1 + len(n))
	b.WriteString(tid.AgentId)
	b.WriteByte('^')
	b.Write(n)
	return b.String()
}

// UrlStatEntry is the URL statistics record a plugin hands to RecordUrlStat. It
// carries no status: the failed histogram follows the span's failure mark as
// it stands at EndSpan. The HTTP plugin sets the mark from
// Http.Server.StatusCodeErrors, and a plugin that records an entry directly
// marks an error status with SetFailure(ErrorCategoryHttpStatus) itself.
type UrlStatEntry struct {
	Url    string
	Method string
}

// Pre-defined service types.
const (
	ServiceTypeGoApp                 = 1800
	ServiceTypeGoFunction            = 1801
	ServiceTypeGoHttpClient          = 9401
	ServiceTypeAsync                 = 100
	ServiceTypeMysql                 = 2100
	ServiceTypeMysqlExecuteQuery     = 2101
	ServiceTypeMssql                 = 2200
	ServiceTypeMssqlExecuteQuery     = 2201
	ServiceTypeOracle                = 2300
	ServiceTypeOracleExecuteQuery    = 2301
	ServiceTypePgSql                 = 2500
	ServiceTypePgSqlExecuteQuery     = 2501
	ServiceTypeCassandraExecuteQuery = 2601
	ServiceTypeMongo                 = 2650
	ServiceTypeMongoExecuteQuery     = 2651
	ServiceTypeGrpc                  = 9160
	ServiceTypeGrpcServer            = 1130
	ServiceTypeMemcached             = 8050
	ServiceTypeRedis                 = 8203
	ServiceTypeKafkaClient           = 8660
	ServiceTypeHbaseClient           = 8800
	ServiceTypeGoElastic             = 9204
)

// Pre-defined annotation keys.
const (
	AnnotationArgs0               = -1
	AnnotationApi                 = 12
	AnnotationSqlId               = 20
	AnnotationSqlUid              = 25
	AnnotationHttpUrl             = 40
	AnnotationHttpParam           = 41
	AnnotationHttpCookie          = 45
	AnnotationHttpStatusCode      = 46
	AnnotationHttpRequestHeader   = 47
	AnnotationHttpResponseHeader  = 55
	AnnotationHttpProxyHeader     = 300
	AnnotationKafkaTopic          = 140
	AnnotationKafkaPartition      = 141
	AnnotationKafkaOffset         = 142
	AnnotationMongoJasonData      = 150
	AnnotationMongoCollectionInfo = 151
	AnnotationEsDsl               = 173
	AnnotationHbaseClientParams   = 320
	AnnotationExceptionChainId    = -52
)

const (
	LogTransactionIdKey = "PtxId"
	LogSpanIdKey        = "PspanId"
	Logged              = 1
	NotLogged           = 0
)

// IsInjected reports whether the carrier already holds a trace context this
// agent's Inject writes: a Pinpoint-TraceID, or the Pinpoint-Sampled marker of
// an unsampled transaction. Presence, not a non-empty value: a header the agent
// injected is a context even when the value it carries is empty. A client
// plugin consults it before starting its event. An outer instrumented layer, a
// wrapper applied twice or a proxy forwarding its inbound headers has already
// written the context, and a second event with a second set of headers would
// leave the receiver reading two values for one key.
func IsInjected(reader DistributedTracingContextReader) bool {
	if _, ok := reader.Get(HeaderTraceId); ok {
		return true
	}
	_, ok := reader.Get(HeaderSampled)
	return ok
}

// IsInjectedBy reports whether the context reader holds is tracer's own: one
// its span injected - an outer instrumented layer of the same call, a wrapper
// applied twice, a message re-sent by the request that sent it - which a
// client plugin leaves to travel alone, as IsInjected describes. Another
// span's context is not: a proxy forwarding its inbound headers, a relay
// copying a consumed record's headers. Sent on as it was, it made the callee
// continue under the span id the caller had handed this span, two spans of
// one transaction sharing it, and this span's call went unrecorded. A plugin
// clears that context (IsInjectedHeader) and injects its own. A tracer that
// stands for no transaction injects nothing, so for it any context travels as
// it is, and so does it for a tracer the agent did not make.
func IsInjectedBy(tracer Tracer, reader DistributedTracingContextReader) bool {
	if n, ok := tracer.(nestedTracer); ok {
		tracer = n.Tracer
	}
	switch t := tracer.(type) {
	case *span:
		// Inject writes the span's own id as the callee's parent.
		v, ok := reader.Get(HeaderParentSpanId)
		return ok && v == strconv.FormatInt(t.spanId, 10)
	case *noopSpan:
		if !t.unsampled {
			return true
		}
		// An unsampled span writes the unsampled marker alone.
		_, traced := reader.Get(HeaderTraceId)
		return !traced
	}
	return true
}

// IsInjectedHeader reports whether key, in any case, names a header Inject may
// write: what a plugin clears from a carrier holding another span's context
// (IsInjectedBy) before injecting, since Inject omits a header it has no
// value for and a stale one left in place is read as this injection's own.
func IsInjectedHeader(key string) bool {
	return slices.ContainsFunc(injectedHeaders[:], func(h string) bool { return strings.EqualFold(key, h) })
}

// InjectedHeaders yields the names of the headers Inject may write, for a
// plugin that clears them from, or pre-spells them for, a carrier of its own.
func InjectedHeaders() iter.Seq[string] {
	return slices.Values(injectedHeaders[:])
}

// loweredHeaderKeys spells the injected headers as grpc-go stores metadata
// keys, so a lookup is the MD's direct map hit instead of a lowering per call.
var loweredHeaderKeys = func() map[string]string {
	m := make(map[string]string, len(injectedHeaders))
	for _, k := range injectedHeaders {
		m[k] = strings.ToLower(k)
	}
	return m
}()

// outgoingMetadataReader reads outgoing gRPC metadata as a tracing carrier.
type outgoingMetadataReader metadata.MD

func (m outgoingMetadataReader) Get(key string) (string, bool) {
	l, ok := loweredHeaderKeys[key]
	if !ok {
		l = strings.ToLower(key)
	}
	if v := m[l]; len(v) > 0 {
		return v[0], true
	}
	return "", false
}

// OutgoingGrpcContext decides a gRPC client call against the trace context the
// caller's outgoing metadata already carries, as IsInjectedBy decides an HTTP
// one. A context tracer's own span injected - an outer instrumented layer, an
// interceptor registered twice - makes the call nested (true): it records no
// span event and writes no header, so that context travels alone, where a
// second value left the receiver's Get reading the first. Another span's - a
// gateway forwarding the metadata its own caller sent - is cleared from the
// returned context for this span's: sent on, the callee continued under the
// gateway's own span id, and the gateway's call went unrecorded.
//
// FromOutgoingContext copies the caller's MD: a cost per call that only
// exists when the caller set metadata of its own.
func OutgoingGrpcContext(ctx context.Context, tracer Tracer) (context.Context, bool) {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		return ctx, false
	}
	r := outgoingMetadataReader(md)
	if !IsInjected(r) {
		return ctx, false
	}
	if IsInjectedBy(tracer, r) {
		return ctx, true
	}
	maps.DeleteFunc(md, func(k string, _ []string) bool { return IsInjectedHeader(k) })
	return metadata.NewOutgoingContext(ctx, md), false
}

// OnTracerGoroutine reports whether the calling goroutine is the one tracer's
// call stack runs on - the goroutine its request started on, or for a goroutine
// tracer the one its first span event was opened on. A library callback that
// may run on a goroutine of its own, such as gocql's query observer during a
// page prefetch, records on tracer.NewGoroutineTracer() when it is not: a
// tracer tracks one goroutine (doc/api_contracts.md rule 1). True when the
// agent cannot tell: a goroutine tracer with no event opened yet, goroutine ids
// not readable, a tracer that is not sampled, or one the agent did not make.
func OnTracerGoroutine(tracer Tracer) bool {
	if n, ok := tracer.(nestedTracer); ok {
		tracer = n.Tracer
	}
	t, ok := tracer.(*span)
	if !ok || goIdOffset <= 0 {
		return true
	}
	gid := t.goroutineId.Load()
	return gid == -1 || gid == goIdFromG()
}

// RemoteHost is the host of a peer address, for SpanRecorder.SetRemoteAddress:
// the address without its port, the address itself when it is an IP that
// carries none, and 127.0.0.1 for one that is no network address at all - an
// empty string, or a unix socket path, whose peer is local by definition.
func RemoteHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	if net.ParseIP(addr) != nil {
		return addr
	}
	return "127.0.0.1"
}
