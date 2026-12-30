package pinpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/pinpoint-apm/pinpoint-go-agent/v2/internal/protobuf"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_defaultSpan(t *testing.T) {
	span := defaultSpan(newTestAgent(defaultConfig()))

	assert.Equal(t, span.parentSpanId, int64(-1), "parentSpanId")
	assert.Equal(t, span.parentAppType, -1, "parentAppType is UNDEFINED until a header names one")
	assert.Equal(t, span.eventDepth.Load(), int32(1), "eventDepth")
	assert.Equal(t, span.serviceType, int32(ServiceTypeGoApp), "serviceType")
	assert.NotNil(t, span.eventStack.buf, "stack backed by span.stackBuf")
}

type DistributedTracingContextMap struct {
	m map[string]string
}

// Get reports a key held with an empty value as present - the blank header a
// proxy sends - which is what the carrier interface asks of a source that can
// tell the two apart.
func (r *DistributedTracingContextMap) Get(key string) (string, bool) {
	v, ok := r.m[key]
	return v, ok
}

func (r *DistributedTracingContextMap) Set(key string, val string) {
	r.m[key] = val
}

// valueOnlyCarrier stands for a carrier over a source that hands out a value
// and nothing else - a kratos transport.Header, a plugin adapter written
// against a framework that only has a value getter. It reports what it has as
// present and an empty value as absent, which is how every carrier read before
// Get reported presence.
type valueOnlyCarrier map[string]string

func (c valueOnlyCarrier) Get(key string) (string, bool) {
	v := c[key]
	return v, v != ""
}

func defaultTestSpan() *span {
	return testSpanWithConfig(defaultConfig())
}

// testSpanWithConfig pins the span to config, so callers that need non-default
// limits must set them before the span is created - a live span keeps the
// snapshot it was born with.
func testSpanWithConfig(config *Config) *span {
	return defaultSpan(newTestAgent(config))
}

func Test_span_Extract(t *testing.T) {
	m := map[string]string{
		HeaderTraceId:               "t123456^12345^1",
		HeaderSpanId:                "67890",
		HeaderParentSpanId:          "123",
		HeaderParentApplicationName: "upstream",
		HeaderHost:                  "upstream:8080",
	}

	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m})

	assert.Equal(t, span.txId.AgentId, "t123456", "AgentId")
	assert.Equal(t, span.txId.StartTime, int64(12345), "StartTime")
	assert.Equal(t, span.txId.Sequence, int64(1), "Sequence")
	assert.Equal(t, span.spanId, int64(67890), "spanId")
	assert.Equal(t, span.parentSpanId, int64(123), "parentSpanId")
	assert.Equal(t, "upstream", span.parentAppName, "parentAppName")
	assert.Equal(t, "upstream:8080", span.acceptorHost, "acceptorHost")
}

// Without a Pinpoint-Host header the acceptor host falls back to the endPoint
// the server plugin sets afterwards (SetEndPoint).
func Test_span_Extract_acceptorHostFallback(t *testing.T) {
	m := map[string]string{
		HeaderTraceId:               "t123456^12345^1",
		HeaderSpanId:                "67890",
		HeaderParentSpanId:          "123",
		HeaderParentApplicationName: "upstream",
	}

	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m})
	assert.Empty(t, span.acceptorHost, "no header, no endPoint yet")

	span.SetEndPoint("localhost:8080")
	assert.Equal(t, "localhost:8080", span.acceptorHost, "acceptorHost falls back to the endPoint")
	assert.Equal(t, "localhost:8080", span.endPoint, "endPoint")

	span.SetEndPoint("other:9090")
	assert.Equal(t, "localhost:8080", span.acceptorHost, "the fallback is applied once")

	span.SetAcceptorHost("explicit:1")
	assert.Equal(t, "explicit:1", span.acceptorHost, "SetAcceptorHost still wins")
}

// A Pinpoint-Host header is kept over the endPoint set later.
func Test_span_Extract_acceptorHostHeaderWins(t *testing.T) {
	m := map[string]string{
		HeaderTraceId:               "t123456^12345^1",
		HeaderSpanId:                "67890",
		HeaderParentSpanId:          "123",
		HeaderParentApplicationName: "upstream",
		HeaderHost:                  "upstream:8080",
	}

	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m})
	span.SetEndPoint("localhost:8080")

	assert.Equal(t, "upstream:8080", span.acceptorHost, "acceptorHost")
	assert.Equal(t, "localhost:8080", span.endPoint, "endPoint")
}

func Test_span_Extract_malformedTraceId(t *testing.T) {
	// A malformed or hostile Pinpoint-TraceID must not panic. The span starts
	// a brand new transaction and ignores every other Pinpoint header, so no
	// orphan "root" span pointing at a foreign parent reaches the collector.
	cases := []string{
		"no-separator",    // missing both separators (would index s[1] before)
		"agent^123",       // missing sequence separator (would index s[2] before)
		"agent^bad^worse", // non-numeric time/sequence
		"a^b^c^d",         // 'b' is not a number; a 4th field is ignored
	}
	for _, tid := range cases {
		t.Run(tid, func(t *testing.T) {
			span := defaultTestSpan()
			reader := &DistributedTracingContextMap{m: map[string]string{
				HeaderTraceId:               tid,
				HeaderSpanId:                "67890",
				HeaderParentSpanId:          "123",
				HeaderParentApplicationName: "upstream",
				HeaderHost:                  "upstream:8080",
			}}

			assert.NotPanics(t, func() { span.extractFrom(reader) }, "Extract must not panic")
			assert.Equal(t, span.agent.agentID, span.txId.AgentId, "a new local transaction id is assigned")
			assert.Equal(t, int64(-1), span.parentSpanId, "root span")
			assert.NotEqual(t, int64(67890), span.spanId, "span id header must be ignored")
			assert.NotEqual(t, int64(0), span.spanId, "span id is generated")
			assert.Empty(t, span.parentAppName, "parent app header must be ignored")
			assert.Empty(t, span.acceptorHost, "host header must be ignored")
		})
	}
}

// countActiveSpans totals the registry across shards: a span registered twice
// under different keys would show up as a second entry, and a path that forgot
// to register shows up as none.
func countActiveSpans(agent *agent) int {
	n := 0
	for i := range agent.stats.activeSpan.shards {
		s := &agent.stats.activeSpan.shards[i]
		s.mu.Lock()
		n += len(s.m)
		s.mu.Unlock()
	}
	return n
}

func Test_span_Extract_noTraceId(t *testing.T) {
	// No Pinpoint-TraceID means this request starts a new transaction, so the
	// upstream span/parent headers belong to a trace this span is not part of
	// and must not be adopted - otherwise the collector gets a non-root span
	// whose parent does not exist in the transaction.
	span := defaultTestSpan()
	reader := &DistributedTracingContextMap{m: map[string]string{
		HeaderSpanId:                "67890",
		HeaderParentSpanId:          "123",
		HeaderParentApplicationName: "upstream",
		HeaderParentApplicationType: "1010",
		HeaderParentServiceName:     "upstream-service",
		HeaderHost:                  "upstream:8080",
	}}

	span.extractFrom(reader)

	assert.Equal(t, span.agent.agentID, span.txId.AgentId, "a new local transaction id is assigned")
	assert.Equal(t, int64(-1), span.parentSpanId, "root span")
	assert.NotEqual(t, int64(67890), span.spanId, "span id header must be ignored")
	assert.NotEqual(t, int64(0), span.spanId, "span id is generated")
	assert.Empty(t, span.parentAppName, "parent app header must be ignored")
	assert.Equal(t, -1, span.parentAppType, "parent app type header must be ignored")
	assert.Empty(t, span.parentServiceName, "parent service name header must be ignored")
	assert.Empty(t, span.acceptorHost, "host header must be ignored")
	assert.Equal(t, 1, countActiveSpans(span.agent), "registered as active exactly once")
}

func Test_span_Extract_registersActiveSpanOnce(t *testing.T) {
	for _, tid := range []string{"t123456^12345^1", "malformed", ""} {
		t.Run(tid, func(t *testing.T) {
			span := defaultTestSpan()
			span.extractFrom(&DistributedTracingContextMap{m: map[string]string{
				HeaderTraceId: tid,
				HeaderSpanId:  "67890",
			}})

			assert.Equal(t, 1, countActiveSpans(span.agent), "active span registered once")
			span.end(span.agent)
			assert.Equal(t, 0, countActiveSpans(span.agent), "registered under the final span id")
		})
	}
}

// Two in-flight requests carrying the same headers continue to the same span
// id. Keyed by that id they shared one registry entry, so the active count
// showed one request, and none once the first ended.
func Test_span_Extract_sameHeadersRegisterSeparately(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	headers := map[string]string{
		HeaderTraceId:      "t123456^12345^1",
		HeaderSpanId:       "67890",
		HeaderParentSpanId: "123",
	}
	first, second := defaultSpan(agent), defaultSpan(agent)
	first.extractFrom(&DistributedTracingContextMap{m: headers})
	second.extractFrom(&DistributedTracingContextMap{m: headers})
	assert.Equal(t, first.spanId, second.spanId, "both continue the upstream span id")
	assert.Equal(t, 2, countActiveSpans(agent), "each in-flight request has its own entry")

	first.EndSpan()
	assert.Equal(t, 1, countActiveSpans(agent), "ending one leaves the other active")
	second.EndSpan()
	assert.Equal(t, 0, countActiveSpans(agent))
}

func Test_span_Extract_malformedSpanIds(t *testing.T) {
	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m: map[string]string{
		HeaderTraceId:      "t123456^12345^1",
		HeaderSpanId:       "abc",
		HeaderParentSpanId: "0x10",
	}})

	assert.Equal(t, "t123456", span.txId.AgentId, "valid trace id is kept")
	assert.NotEqual(t, int64(0), span.spanId, "span id is generated on parse failure")
	assert.Equal(t, int64(-1), span.parentSpanId, "parent span id falls back to root")
}

func Test_splitTransactionId(t *testing.T) {
	tests := []struct {
		tid       string
		ok        bool
		agentId   string
		startTime int64
		sequence  int64
	}{
		{"t123456^12345^1", true, "t123456", 12345, 1},
		{"abcdefghijklmnopqrstuvwx^1^2", true, "abcdefghijklmnopqrstuvwx", 1, 2}, // 24-char agentId
		{"a^9223372036854775807^0", true, "a", math.MaxInt64, 0},
		{"", false, "", 0, 0},
		{"abc", false, "", 0, 0},
		{"abc^1", false, "", 0, 0},
		{"agent^abc^1", false, "", 0, 0},
		{"agent^1^abc", false, "", 0, 0},
		{"agent^^1", false, "", 0, 0},
		{"agent^1^", false, "", 0, 0},
		{"^1^2", false, "", 0, 0},
		// No length bound on the agent id here: the bound applies when an agent
		// registers its own id, not when it parses this header.
		{"abcdefghijklmnopqrstuvwxy^1^2", true, "abcdefghijklmnopqrstuvwxy", 1, 2}, // 25 chars
		{"a^9223372036854775808^0", false, "", 0, 0},                               // overflows int64
		{"a^123456789012345678901^0", false, "", 0, 0},                             // 21 digits: overflows int64
		// A sign, leading zeros and any length that still fits an int64 parse.
		{"agent^-1^1", true, "agent", -1, 1},           // negative start time
		{"a^+1^-2", true, "a", 1, -2},                  // '+' prefix, negative sequence
		{"a^000000000000000000001^2", true, "a", 1, 2}, // 21 chars, leading zeros, fits int64
		{"a^1^2^3", true, "a", 1, 2},                   // 4th field ignored, not rejected
		{"a^1^2^", true, "a", 1, 2},                    // trailing delimiter after sequence
		{"a^b^c^d", false, "", 0, 0},                   // still rejected: 'b' is not a number
		{"a^ 1^2", false, "", 0, 0},                    // no whitespace allowed
		{"a^1^0x10", false, "", 0, 0},                  // base 10 only
		{"a^1^1_0", false, "", 0, 0},                   // no underscore separators
		// The agent id is re-emitted in outbound Pinpoint-TraceID headers and
		// reported to the collector, so it is held to the id charset instead
		// of being echoed as received.
		{"AZm7kQ2vRtYpLxNc0dHgUw^1^2", true, "AZm7kQ2vRtYpLxNc0dHgUw", 1, 2}, // v4 base64url agent id
		{"agent.host-1_x^1^2", true, "agent.host-1_x", 1, 2},                 // '.', '-', '_' allowed
		{"bad agent^1^2", false, "", 0, 0},                                   // space
		{"bad\r\nagent^1^2", false, "", 0, 0},                                // CRLF: header injection on inject
		{"bad\x00agent^1^2", false, "", 0, 0},                                // NUL
		{"agent/../x^1^2", false, "", 0, 0},                                  // '/'
		{"에이전트^1^2", false, "", 0, 0},                                        // non-ASCII
		// A 16-byte id (V2): the start time field holds the version. One this
		// agent does not know is another agent's to read, so it is kept too.
		{"-_ECAwQFBgcICQoLDA0ODw^2^0", true, "-_ECAwQFBgcICQoLDA0ODw", 2, 0},
		{"-_ECAwQFBgcICQoLDA0ODw^3^0", true, "-_ECAwQFBgcICQoLDA0ODw", 3, 0},
	}
	for _, tt := range tests {
		t.Run(tt.tid, func(t *testing.T) {
			agentId, startTime, sequence, ok := splitTransactionId(tt.tid)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.agentId, agentId)
			assert.Equal(t, tt.startTime, startTime)
			assert.Equal(t, tt.sequence, sequence)
		})
	}
}

// Test_TransactionId_String pins the hand-rolled formatter to the "%s^%d^%d" it
// replaced, including the widest int64s - which is what sizes its stack buffer.
func Test_TransactionId_String(t *testing.T) {
	for _, tid := range []TransactionId{
		{"t123456", 12345, 1},
		{"", 0, 0},
		{"agent-id", math.MinInt64, math.MaxInt64},
		{"agent-id", math.MaxInt64, math.MinInt64},
		{"agent-id", -1, -1},
	} {
		want := fmt.Sprintf("%s^%d^%d", tid.AgentId, tid.StartTime, tid.Sequence)
		assert.Equal(t, want, tid.String())
	}
}

// A 16-byte transaction id (V2) from a caller travels in the three fields of a
// V1 id, and the collector drops a span whose V2 id is not exactly the one that
// was created: every way out of the agent must carry it as it came in.
func Test_TransactionId_V2PassesThrough(t *testing.T) {
	const encoded = "-_ECAwQFBgcICQoLDA0ODw" // base64url, with both of its non-alphanumeric characters
	const tid = encoded + "^2^0"

	config := defaultConfig()
	config.Set(CfgErrorTraceCallStack, true)
	agent := newTestAgent(config)
	tracer := agent.NewSpanTracerWithReader("op", "/rpc", &DistributedTracingContextMap{map[string]string{
		HeaderTraceId:      tid,
		HeaderSpanId:       "67890",
		HeaderParentSpanId: "123",
	}})
	assert.Equal(t, tid, tracer.TransactionId().String(), "the id the log plugins write")
	assert.Equal(t, int64(67890), tracer.SpanId(), "the trace is continued")

	tracer.NewSpanEvent("call")
	out := make(map[string]string)
	tracer.Inject(&DistributedTracingContextMap{out})
	assert.Equal(t, tid, out[HeaderTraceId], "outbound header")
	tracer.SpanEvent().SetError(errors.New("boom"))

	async := tracer.NewGoroutineTracer()
	async.NewSpanEvent("async")
	async.EndSpanEvent()
	async.EndSpan() // sent as a span chunk
	tracer.EndSpanEvent()
	tracer.EndSpan()

	assertV2 := func(txId *pb.PTransactionId, what string) {
		t.Helper()
		assert.Equal(t, encoded, txId.GetAgentId(), what)
		assert.Equal(t, int64(2), txId.GetAgentStartTime(), what)
		assert.Equal(t, int64(0), txId.GetSequence(), what)
	}

	builder := acquireSpanMessageBuilder()
	defer releaseSpanMessageBuilder(builder)
	var spans, chunks int
	for chunk, ok := agent.spanQueue.tryDequeue(); ok; chunk, ok = agent.spanQueue.tryDequeue() {
		msg := builder.makePSpanMessage(chunk)
		if c := msg.GetSpanChunk(); c != nil {
			chunks++
			assertV2(c.GetTransactionId(), "span chunk")
		} else {
			spans++
			assertV2(msg.GetSpan().GetTransactionId(), "span")
		}
	}
	assert.Equal(t, 1, spans, "spans sent")
	assert.Equal(t, 1, chunks, "span chunks sent")

	var exceptions int
	for len(agent.metaChan) > 0 {
		if md, ok := (<-agent.metaChan).(exceptionMeta); ok {
			exceptions++
			assertV2(makePExceptionMetaData(&md).GetTransactionId(), "exception metadata")
		}
	}
	assert.Equal(t, 1, exceptions, "exception metadata sent")
}

// With TraceId.Version 2 a new transaction gets a 16-byte id, a continued one
// keeps the id it came with, and an agent that creates V1 ids continues it.
func Test_TraceIdVersion(t *testing.T) {
	// newAgentStruct rather than newTestAgent: it reads the option.
	newAgent := func(opts ...ConfigOption) *agent {
		config, err := NewConfig(append(opts, WithAppName("testApp"), WithUidVersion("v3"))...)
		require.NoError(t, err)
		config.objName, err = resolveObjectName(config)
		require.NoError(t, err)
		agent := newAgentStruct(config)
		agent.enable.Store(true)
		return agent
	}
	v1, v2 := newAgent(), newAgent(WithTraceIdVersion(2))
	call := func(agent *agent, headers map[string]string) (Tracer, map[string]string) {
		tracer := agent.NewSpanTracerWithReader("op", "/rpc", &DistributedTracingContextMap{headers})
		tracer.NewSpanEvent("call")
		out := make(map[string]string)
		tracer.Inject(&DistributedTracingContextMap{out})
		return tracer, out
	}

	started, sent := call(v2, map[string]string{})
	id := started.TransactionId()
	assert.Len(t, id.AgentId, 22)
	assert.Equal(t, int64(2), id.StartTime)
	assert.Zero(t, id.Sequence)
	assert.Equal(t, id.String(), sent[HeaderTraceId])

	continued, sent := call(v1, sent)
	assert.Equal(t, id, continued.TransactionId(), "a V2 id at a V1 agent")
	assert.Equal(t, id.String(), sent[HeaderTraceId])

	other, _ := call(v2, map[string]string{})
	assert.NotEqual(t, id, other.TransactionId(), "each transaction has its own id")

	started, sent = call(v1, map[string]string{})
	assert.Equal(t, TransactionId{v1.agentID, v1.startTime, 1}, started.TransactionId())
	continued, _ = call(v2, sent)
	assert.Equal(t, started.TransactionId(), continued.TransactionId(), "a V1 id at a V2 agent")
}

// stubSpanIdGenerator hands out ids in order and restores the real generator
// when the test ends.
func stubSpanIdGenerator(t *testing.T, ids ...int64) {
	orig := generateSpanId
	generateSpanId = func() int64 {
		id := ids[0]
		ids = ids[1:]
		return id
	}
	t.Cleanup(func() {
		assert.Empty(t, ids, "unused stub ids")
		generateSpanId = orig
	})
}

func Test_nextSpanId(t *testing.T) {
	tests := []struct {
		name         string
		spanId       int64
		parentSpanId int64
		generated    []int64
		want         int64
	}{
		{"no collision", 10, 20, []int64{30}, 30},
		{"collides with spanId", 10, 20, []int64{10, 30}, 30},
		{"collides with parentSpanId", 10, 20, []int64{20, 30}, 30},
		{"collides with the null id", 10, 20, []int64{-1, 30}, 30},
		{"collides more than once", 10, 20, []int64{10, -1, 20, 30}, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubSpanIdGenerator(t, tt.generated...)
			assert.Equal(t, tt.want, nextSpanId(tt.spanId, tt.parentSpanId), "nextSpanId")
		})
	}
}

func Test_span_Inject(t *testing.T) {
	m := make(map[string]string)

	span := defaultTestSpan()
	span.txId.AgentId = "t123456"
	span.txId.StartTime = int64(12345)
	span.txId.Sequence = int64(1)
	span.NewSpanEvent("t")

	span.Inject(&DistributedTracingContextMap{m})
	assert.Equal(t, m[HeaderTraceId], span.txId.String(), "headerTraceId")

	// The normal path still carries every header it always has.
	for _, h := range []string{HeaderTraceId, HeaderSpanId, HeaderParentSpanId,
		HeaderFlags, HeaderParentApplicationName, HeaderParentApplicationType} {
		assert.Contains(t, m, h, h)
	}
	// The namespace header is omitted rather than sent empty: a
	// receiver comparing it against its own value rejects an empty one
	// and starts a new trace instead of continuing this one.
	assert.NotContains(t, m, HeaderParentApplicationNamespace, HeaderParentApplicationNamespace)
}

// Pinpoint-Host names the node being called; with nothing to name, the header is
// left out rather than sent empty.
func Test_span_Inject_Host(t *testing.T) {
	tests := []struct {
		name          string
		destinationId string
		want          bool
	}{
		{"a recorded destination is sent", "my-cluster", true},
		{"an empty destination is omitted", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			span.NewSpanEvent("t").SpanEvent().SetDestination(tt.destinationId)

			m := make(map[string]string)
			span.Inject(&DistributedTracingContextMap{m})

			if tt.want {
				assert.Equal(t, tt.destinationId, m[HeaderHost], HeaderHost)
			} else {
				assert.NotContains(t, m, HeaderHost, HeaderHost)
			}
		})
	}
}

// endPoint (the address actually contacted) and destinationId (the logical node
// label) are independent: Inject fills in only an endPoint the plugin left
// unset, and never overwrites one it recorded.
func Test_span_Inject_EndPoint(t *testing.T) {
	tests := []struct {
		name          string
		endPoint      string
		destinationId string
		want          string
	}{
		{"a recorded endPoint survives", "a", "my-cluster", "a"},
		{"an unset endPoint falls back to the destination", "", "my-cluster", "my-cluster"},
		{"nothing recorded stays empty", "", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			se := span.NewSpanEvent("t").SpanEvent()
			se.SetEndPoint(tt.endPoint)
			se.SetDestination(tt.destinationId)

			span.Inject(&DistributedTracingContextMap{make(map[string]string)})

			cur, ok := span.eventStack.peek()
			if assert.True(t, ok, "event stack") {
				assert.Equal(t, tt.want, cur.endPoint, "endPoint")
				assert.Equal(t, tt.destinationId, cur.destinationId, "destinationId")
			}
		})
	}
}

func Test_span_Inject_EventOverflow(t *testing.T) {
	// Overflow limits profiling detail; it is not a sampling decision. The
	// trace context must still be written or the downstream starts a new
	// trace and the call chain is cut here.
	// The limits are the smallest publishable ones: publishing a snapshot
	// (publishFrom) clamps MaxCallStackDepth to minEventDepth and
	// MaxCallStackSequence to minEventSequence, so the event counts below are
	// what it takes to overflow them.
	tests := []struct {
		name     string
		limitOpt string
		limit    int
		overflow func(s *span)
	}{
		{"depth overflow - ancestor event left on the stack", CfgSpanMaxCallStackDepth, minEventDepth, func(s *span) {
			for i := 0; i <= minEventDepth+1; i++ {
				s.NewSpanEvent("t1")
			}
		}},
		{"sequence overflow - empty stack", CfgSpanMaxCallStackSequence, minEventSequence, func(s *span) {
			for i := 0; i < minEventSequence; i++ {
				s.NewSpanEvent("t1").EndSpanEvent()
			}
			s.NewSpanEvent("t2")
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := defaultConfig()
			config.Set(tt.limitOpt, tt.limit)
			s := testSpanWithConfig(config)
			s.spanId = int64(12345)
			s.txId = TransactionId{AgentId: "t123456", StartTime: int64(12345), Sequence: int64(1)}
			tt.overflow(s)
			assert.Equal(t, s.eventOverflow.Load(), int32(1), "eventOverflow")

			m := make(map[string]string)
			s.Inject(&DistributedTracingContextMap{m})

			assert.Equal(t, m[HeaderTraceId], s.txId.String(), "HeaderTraceId")
			assert.Equal(t, m[HeaderParentSpanId], "12345", "HeaderParentSpanId")
			assert.NotEmpty(t, m[HeaderSpanId], "HeaderSpanId")
			assert.NotEqual(t, m[HeaderSpanId], m[HeaderParentSpanId], "nextSpanId != spanId")

			// the dropped event carries no link back, and an ancestor event
			// must not be credited with a call it did not make
			if se, ok := s.eventStack.peek(); ok {
				assert.Equal(t, se.nextSpanId, int64(noneSpanId), "ancestor event nextSpanId")
			}

			// The overflowed event is dropped, but the destination it recorded
			// is not: without Pinpoint-Host the downstream cannot fill in
			// acceptorHost, endPoint or remoteAddr.
			assert.NotContains(t, m, HeaderHost, "no destination recorded")

			s.SpanEvent().SetDestination("my-cluster")
			m2 := make(map[string]string)
			s.Inject(&DistributedTracingContextMap{m2})
			assert.Equal(t, "my-cluster", m2[HeaderHost], HeaderHost)

			// and it belongs to this overflow only
			s.EndSpanEvent()
			assert.Equal(t, int32(0), s.eventOverflow.Load(), "eventOverflow")
			assert.Empty(t, s.overflowSe.destination(), "destination cleared")
		})
	}
}

func Test_span_NewSpanEvent(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("t1")
	assert.Equal(t, span.eventSequence.Load(), int32(1), "eventSequence")
	assert.Equal(t, span.eventDepth.Load(), int32(2), "eventDepth")
	assert.Equal(t, span.eventStack.len(), int(1), "stack.len")

	se, exist := span.eventStack.peek()
	assert.Equal(t, exist, true, "eventStack.peek")
	assert.Equal(t, se.operationName, "t1", "operationName")
}

func Test_span_NewSpanEventDepthOverflow(t *testing.T) {
	config := defaultConfig()
	config.Set(CfgSpanMaxCallStackDepth, 3)
	s := testSpanWithConfig(config)

	// 4 levels fit and only the 5th overflows.
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")

	assert.Equal(t, s.eventSequence.Load(), int32(4), "eventSequence")
	assert.Equal(t, s.eventDepth.Load(), int32(5), "eventDepth")
	assert.Equal(t, s.eventOverflow.Load(), int32(1), "eventOverflow")
	assert.Equal(t, s.eventOverflowLog.Load(), true, "eventOverflowLog")
	assert.Equal(t, s.eventStack.len(), 4, "stack.len()")

	s.EndSpanEvent()
	assert.Equal(t, s.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, s.eventStack.len(), 4, "stack.len()")

	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 3, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 2, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 1, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 0, "stack.len()")

	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")
	s.NewSpanEvent("t1")

	assert.Equal(t, s.eventSequence.Load(), int32(8), "eventSequence")
	assert.Equal(t, s.eventDepth.Load(), int32(5), "eventDepth")
	assert.Equal(t, s.eventOverflow.Load(), int32(1), "eventOverflow")
	assert.Equal(t, s.eventOverflowLog.Load(), true, "eventOverflowLog")
	assert.Equal(t, s.eventStack.len(), 4, "stack.len()")

	// Overflowed events record nothing, except the destination the
	// span keeps for Inject's Pinpoint-Host.
	ose, ok := s.SpanEvent().(*overflowSpanEvent)
	assert.Equal(t, ok, true, "overflowSpanEvent")
	ose.SetDestination("my-cluster")
	assert.Equal(t, "my-cluster", s.overflowSe.destination(), "destination")

	tracer := s.NewGoroutineTracer()
	noop, ok := tracer.(*noopSpan)
	assert.Equal(t, ok, true, "noopSpan")
	assert.Equal(t, noop.IsSampled(), false, "IsSampled")
	assert.Equal(t, noop.SpanId(), int64(0), "SpanId")
	assert.False(t, noop.withStats.Load(), "SpanId")

	s.EndSpanEvent()
	assert.Equal(t, s.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, s.eventStack.len(), 4, "stack.len()")

	_, ok = s.SpanEvent().(*noopSpanEvent)
	assert.Equal(t, ok, false, "noopSpanEvent")

	se, ok := s.SpanEvent().(*spanEvent)
	assert.Equal(t, ok, true, "spanEvent")
	assert.Equal(t, se.depth, int32(4), "depth")
	assert.Equal(t, se.sequence, int32(7), "sequence")

	tracer = s.NewGoroutineTracer()
	ss, ok := tracer.(*span)
	assert.Equal(t, ok, true, "span")
	assert.Equal(t, tracer.IsSampled(), true, "IsSampled")
	assert.Equal(t, ss.isAsyncSpan(), true, "isAsyncSpan")
	tracer.EndSpan()

	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 3, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 2, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 1, "stack.len()")
	s.EndSpanEvent()
	assert.Equal(t, s.eventStack.len(), 0, "stack.len()")
}

// Span.MaxCallStackDepth allows max+1 nesting levels: the limit is compared
// with the events already open, so with max=3 the 4th event is still
// recorded, at depth 4, and only the 5th overflows.
func Test_span_NewSpanEventDepthBoundary(t *testing.T) {
	for _, max := range []int{minEventDepth, 3} {
		t.Run(fmt.Sprintf("max=%d", max), func(t *testing.T) {
			config := defaultConfig()
			config.Set(CfgSpanMaxCallStackDepth, max)
			s := testSpanWithConfig(config)

			for i := 0; i <= max; i++ {
				s.NewSpanEvent("t")
				assert.Equal(t, int32(0), s.eventOverflow.Load(), "level %d fits", i+1)
			}

			s.NewSpanEvent("t")
			assert.Equal(t, int32(1), s.eventOverflow.Load(), "level %d overflows", max+2)

			for i := 0; i < max+2; i++ {
				s.EndSpanEvent()
			}
			// popped deepest first, so the recorded depths run max+1 .. 1
			if assert.Len(t, s.spanEvents, max+1, "recorded events") {
				for i, se := range s.spanEvents {
					assert.Equal(t, int32(max+1-i), se.depth, "depth")
				}
			}
		})
	}

	t.Run("unlimited", func(t *testing.T) {
		config := defaultConfig()
		config.Set(CfgSpanMaxCallStackDepth, -1)
		s := testSpanWithConfig(config)
		for i := 0; i < 200; i++ {
			s.NewSpanEvent("t")
		}
		assert.Equal(t, int32(0), s.eventOverflow.Load(), "no depth overflow")
	})
}

func Test_span_NewSpanEventSequenceOverflow(t *testing.T) {
	config := defaultConfig()
	config.Set(CfgSpanMaxCallStackSequence, 5)
	span := testSpanWithConfig(config)

	span.NewSpanEvent("t1").EndSpanEvent()
	span.NewSpanEvent("t1").EndSpanEvent()
	span.NewSpanEvent("t1").EndSpanEvent()
	span.NewSpanEvent("t1")
	span.NewSpanEvent("t1")
	assert.Equal(t, span.eventSequence.Load(), int32(5), "eventSequence")
	assert.Equal(t, span.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(3), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 2, "stack.len()")

	span.NewSpanEvent("t1")
	assert.Equal(t, span.eventSequence.Load(), int32(5), "eventSequence")
	assert.Equal(t, span.eventOverflow.Load(), int32(1), "eventOverflow")
	assert.Equal(t, span.eventOverflowLog.Load(), true, "eventOverflowLog")
	assert.Equal(t, span.eventDepth.Load(), int32(3), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 2, "stack.len()")

	span.NewSpanEvent("t1")
	assert.Equal(t, span.eventSequence.Load(), int32(5), "eventSequence")
	assert.Equal(t, span.eventOverflow.Load(), int32(2), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(3), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 2, "stack.len()")

	span.EndSpanEvent()
	assert.Equal(t, span.eventOverflow.Load(), int32(1), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(3), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 2, "stack.len()")

	span.EndSpanEvent()
	assert.Equal(t, span.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(3), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 2, "stack.len()")

	span.EndSpanEvent()
	assert.Equal(t, span.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(2), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 1, "stack.len()")

	span.EndSpanEvent()
	assert.Equal(t, span.eventOverflow.Load(), int32(0), "eventOverflow")
	assert.Equal(t, span.eventDepth.Load(), int32(1), "eventDepth")
	assert.Equal(t, span.eventStack.len(), 0, "stack.len()")
}

func Test_span_EndSpan(t *testing.T) {
	type args struct {
		spanEvents []string
	}
	tests := []struct {
		name string
		args args
	}{
		{"check end span without span events", args{[]string{}}},
		{"check end span clears all the span events", args{[]string{"t1", "t2", "t3"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			for _, event := range tt.args.spanEvents {
				span.NewSpanEvent(event)
			}
			span.EndSpan()
			assert.Equal(t, span.eventStack.len(), 0, "stack.len()")
		})
	}
}

// A Tracer instruments a single call stack, but plugins cannot always keep one
// on a single goroutine - a gRPC client stream, gocql's speculative execution
// and pgxpool's background dial all pair events from goroutines the library
// spawns. That misuse may corrupt the trace, but it must never be a data race
// on the span's counters. Run under -race.
func Test_span_ConcurrentEventPairingIsRaceFree(t *testing.T) {
	span := defaultTestSpan()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Go(func() {
			for i := 0; i < 500; i++ {
				span.NewSpanEvent("concurrent")
				span.EndSpanEvent()
			}
		})
	}
	wg.Wait()
	span.EndSpan()
}

func Test_span_EndSpanEvent(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("t1")
	span.NewSpanEvent("t2")
	assert.Equal(t, span.eventStack.len(), int(2), "stack.len()")
	span.EndSpanEvent()
	assert.Equal(t, span.eventStack.len(), int(1), "stack.len()")
	span.EndSpanEvent()
	assert.Equal(t, span.eventStack.len(), int(0), "stack.len()")
	span.EndSpanEvent()
	assert.Equal(t, span.eventStack.len(), int(0), "stack.len()")
}

func Test_span_NewGoroutineTracer(t *testing.T) {
	s := defaultTestSpan()
	s.NewSpanEvent("t1")
	a := s.NewGoroutineTracer()

	se, _ := s.eventStack.peek()
	assert.Equal(t, se.asyncId, int32(1), "asyncId")
	assert.Equal(t, se.asyncSeqGen, int32(1), "asyncSeqGen")

	as := a.(*span)
	assert.Equal(t, as.agent, s.agent, "agent")
	assert.Equal(t, as.txId, s.txId, "txId")
	assert.Equal(t, as.spanId, s.spanId, "spanId")

	ase, _ := as.eventStack.peek()
	assert.Equal(t, ase.serviceType, int32(100), "serviceType")
}

func Test_span_WrapGoroutine(t *testing.T) {
	s := defaultTestSpan()
	s.NewSpanEvent("t1")
	f := s.WrapGoroutine("t1", func(ctx context.Context) {
		tracer := FromContext(ctx)
		as := tracer.(*span)
		assert.Equal(t, as.agent, s.agent, "agent")
		assert.Equal(t, as.txId, s.txId, "txId")
		assert.Equal(t, as.spanId, s.spanId, "spanId")

		ase, _ := as.eventStack.peek()
		assert.Equal(t, ase.serviceType, int32(ServiceTypeGoFunction), "serviceType")
		assert.Equal(t, as.eventStack.len(), 2, "stack.len()")
	}, context.Background())

	se, _ := s.eventStack.peek()
	assert.Equal(t, se.asyncId, int32(1), "asyncId")
	assert.Equal(t, se.asyncSeqGen, int32(1), "asyncSeqGen")

	f()
}

func TestSpan_RecordUrlStat_URLStatIsFirstWinsOnUrl(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgHttpUrlStatEnable, true)
	span := newSampledSpan(newTestAgent(cfg), "op", "/rpc")

	span.RecordUrlStat(UrlStatEntry{Url: "/api/v1/users/{id}", Method: "GET"})
	span.RecordUrlStat(UrlStatEntry{Url: "/api/v1/users/42", Method: "POST"})

	assert.Equal(t, "/api/v1/users/{id}", span.urlStat.Url, "first Url is kept")
	assert.Equal(t, "POST", span.urlStat.Method, "Method is last-wins")
}

// The urlStatUnknown stand-in is not a recorded Url: a first call without a
// Url does not claim the slot, so a later real Url fills it.
func TestSpan_RecordUrlStat_URLStatUnknownDoesNotClaimUrl(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgHttpUrlStatEnable, true)
	span := newSampledSpan(newTestAgent(cfg), "op", "/rpc")

	span.RecordUrlStat(UrlStatEntry{Method: "GET"})
	assert.Equal(t, urlStatUnknown, span.urlStat.Url)

	span.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
	assert.Equal(t, "/users/{id}", span.urlStat.Url, "a real Url replaces the stand-in")

	span.RecordUrlStat(UrlStatEntry{Method: "GET"})
	assert.Equal(t, "/users/{id}", span.urlStat.Url, "an empty Url does not clear a recorded one")
}

// With Http.UrlStat.Enable off nothing is recorded.
func TestSpan_RecordUrlStat_URLStatDisabledRecordsNothing(t *testing.T) {
	span := newSampledSpan(newTestAgent(defaultConfig()), "op", "/rpc")

	span.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
	assert.Nil(t, span.urlStat)
}

func TestSpan_EndSpanTwiceCountsOnce(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	span := defaultSpan(agent)

	span.EndSpan()
	span.EndSpan()

	var requests int64
	for i := range agent.stats.shards {
		requests += agent.stats.shards[i].counters[statRequestCount].Load()
	}
	assert.Equal(t, int64(1), requests, "response time collected once")
}

func TestNoopSpan_EndSpanTwiceCountsOnce(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	span := newUnSampledSpan(agent, "/")

	span.SetFailure()
	assert.Equal(t, int32(1), span.statusErr.Load(), "unsampled span still records failure")

	span.EndSpan()
	span.EndSpan()

	var requests int64
	for i := range agent.stats.shards {
		requests += agent.stats.shards[i].counters[statRequestCount].Load()
	}
	assert.Equal(t, int64(1), requests, "response time collected once")
}

// Span ids are int64: bitSize 0 (platform int) dropped an upstream node's id
// on a 32-bit build, silently breaking the trace chain.
func TestSpan_ExtractParsesFullRangeSpanId(t *testing.T) {
	span := defaultSpan(newTestAgent(defaultConfig()))
	reader := &DistributedTracingContextMap{m: map[string]string{
		HeaderTraceId:      "agent^1^1",
		HeaderSpanId:       "9007199254740993",
		HeaderParentSpanId: "-9007199254740993",
	}}

	span.extractFrom(reader)
	assert.Equal(t, int64(9007199254740993), span.spanId, "spanId")
	assert.Equal(t, int64(-9007199254740993), span.parentSpanId, "parentSpanId")
}

// generateSpanId must draw negative ids too, and a negative id has to survive
// the round trip out through Inject and back in through extract.
func TestSpan_GeneratedSpanIdCoversFullInt64Range(t *testing.T) {
	negative := false
	for i := 0; i < 10_000 && !negative; i++ {
		negative = generateSpanId() < 0
	}
	assert.True(t, negative, "generateSpanId draws negative ids")

	// Two ids: the span's own, and the one Inject draws for the next node.
	stubSpanIdGenerator(t, math.MinInt64, math.MaxInt64)
	span := defaultSpan(newTestAgent(defaultConfig()))
	span.extractFrom(&DistributedTracingContextMap{m: map[string]string{}})
	assert.Equal(t, int64(math.MinInt64), span.spanId, "generated spanId")

	m := make(map[string]string)
	span.Inject(&DistributedTracingContextMap{m})

	next := defaultSpan(newTestAgent(defaultConfig()))
	next.extractFrom(&DistributedTracingContextMap{m: m})
	assert.Equal(t, int64(math.MaxInt64), next.spanId, "spanId after round trip")
	assert.Equal(t, int64(math.MinInt64), next.parentSpanId, "parentSpanId after round trip")
}

// EndSpanEvent records a panic and re-panics; the value an upstream recover
// sees must be the original one, or sentinel comparisons stop matching.
func TestSpan_EndSpanEventRepanicsOriginalValue(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("event")

	var got any
	func() {
		defer func() { got = recover() }()
		defer span.EndSpanEvent()
		panic("sentinel")
	}()

	assert.Equal(t, "sentinel", got, "original panic value preserved")
}

// A call stack overflow blocks span events only; span.SetError must still
// record the transaction failure and its exception info on the PSpan.
func TestSpan_SetErrorDuringEventOverflow(t *testing.T) {
	config := defaultConfig()
	config.Set(CfgSpanMaxCallStackDepth, 1) // clamped to minEventDepth
	agent := newTestAgent(config)
	agent.spanGrpc = newMockSpanGrpc(agent)

	span := defaultSpan(agent)
	for span.eventOverflow.Load() == 0 {
		span.NewSpanEvent("t")
	}
	span.SetError(fmt.Errorf("boom"))

	agent.spanGrpc.sendSpanBatchAsync([]*spanChunk{span.newEventChunk(true)})
	agent.spanGrpc.awaitInFlightSpanBatch()

	client := agent.spanGrpc.spanClient.(*mockSpanGrpcClient)
	batch := client.lastRequest().GetSpan()
	if !assert.Len(t, batch, 1) {
		return
	}
	pspan := batch[0].GetSpan()
	assert.Equal(t, int32(ErrorCategoryException), pspan.GetErr(), "Err")
	if assert.NotNil(t, pspan.GetExceptionInfo(), "ExceptionInfo") {
		assert.Equal(t, "boom", pspan.GetExceptionInfo().GetStringValue().GetValue())
	}
}

// span.SetError takes the same optional error name as spanEvent.SetError, so
// both recorders group errors in the UI the same way.
func TestSpan_SetErrorName(t *testing.T) {
	tests := []struct {
		name      string
		errorName []string
		want      string
	}{
		{"defaults to the Go type name", nil, "errors.errorString"},
		{"given name wins", []string{"MyError"}, "MyError"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			span.SetError(io.EOF, tt.errorName...)
			assert.Equal(t, span.agent.cacheError(tt.want), span.errorFuncId, "errorFuncId")
		})
	}
}

func TestSpan_SetErrorAfterEndSpanIsNoop(t *testing.T) {
	span := defaultSpan(newTestAgent(defaultConfig()))
	span.EndSpan()
	span.SetError(fmt.Errorf("late"))

	assert.Equal(t, int32(0), span.err.Load(), "err")
	assert.Equal(t, "", span.errorString, "errorString")
}

// doc/api_contracts.md 3: nothing recorded after EndSpan is sent, so the span
// level setters drop the write the way the span event ones do.
func TestSpan_SettersAfterEndSpanAreNoop(t *testing.T) {
	span := defaultSpan(newTestAgent(defaultConfig()))
	span.SetServiceType(ServiceTypeGoFunction)
	span.SetRpcName("/rpc")
	span.SetRemoteAddress("10.0.0.1")
	span.SetEndPoint("host:8080")
	span.SetAcceptorHost("acceptor")
	span.SetLogging(1)
	span.Annotations().AppendString(AnnotationHttpUrl, "/rpc")
	span.EndSpan()

	span.SetServiceType(ServiceTypeGoHttpClient)
	span.SetRpcName("late")
	span.SetRemoteAddress("late")
	span.SetEndPoint("late")
	span.SetAcceptorHost("late")
	span.SetLogging(2)
	span.SetFailure()
	span.Annotations().AppendString(AnnotationHttpUrl, "late")

	assert.Equal(t, int32(ServiceTypeGoFunction), span.serviceType, "serviceType")
	assert.Equal(t, "/rpc", span.rpcName, "rpcName")
	assert.Equal(t, "10.0.0.1", span.remoteAddr, "remoteAddr")
	assert.Equal(t, "host:8080", span.endPoint, "endPoint")
	assert.Equal(t, "acceptor", span.acceptorHost, "acceptorHost")
	assert.Equal(t, int32(1), span.loggingInfo.Load(), "loggingInfo")
	assert.Equal(t, int32(0), span.err.Load(), "err")
	assert.Equal(t, int32(0), span.statusErr.Load(), "statusErr")
	assert.Len(t, span.annotations.getList(), 1, "annotations")
}

// The event that records a panic is recorded before the panic is re-raised.
func TestSpan_EndSpanEventRecordsPanickedEvent(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("event")

	func() {
		defer func() { recover() }()
		defer span.EndSpanEvent()
		panic("sentinel")
	}()

	if assert.Len(t, span.spanEvents, 1, "panicked event recorded") {
		assert.Equal(t, "sentinel", span.spanEvents[0].errorString)
		assert.True(t, span.spanEvents[0].finished.Load(), "recorded before end() marked it finished")
	}
}

// Setters on a pointer kept past EndSpanEvent are dropped: the event may
// already be in a chunk the sender goroutine is serializing.
func TestSpanEvent_SettersAfterEndAreNoops(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("event")
	se := span.SpanEvent().(*spanEvent)
	span.EndSpanEvent()

	se.SetError(errors.New("late"))
	se.SetServiceType(ServiceTypeMysql)
	se.SetDestination("db")
	se.SetEndPoint("host:1")
	se.SetSQL("select 1", "")
	se.Annotations().AppendString(AnnotationApi, "late")

	assert.True(t, se.finished.Load())
	assert.Equal(t, "", se.errorString)
	assert.Equal(t, int32(ServiceTypeGoFunction), se.serviceType)
	assert.Equal(t, "", se.destinationId)
	assert.Equal(t, "", se.endPoint)
	assert.Empty(t, se.annotations.values)
	_, noop := se.Annotations().(*noopAnnotation)
	assert.True(t, noop, "Annotations after end is a no-op collector")
}

// Run under -race: late setters race with the sender serializing the chunk.
func TestSpanEvent_LateSetterConcurrentWithSenderIsRaceFree(t *testing.T) {
	span := defaultTestSpan()
	span.operationName = "op"
	span.apiId = 0 // exercise the builder-local AnnotationApi fallback
	span.NewSpanEvent("event")
	se := span.SpanEvent().(*spanEvent)
	se.apiId = 0
	span.EndSpanEvent()
	span.EndSpan()

	chunk, ok := span.agent.spanQueue.tryDequeue()
	if !assert.True(t, ok) {
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; i < 100; i++ {
			se.SetError(errors.New("late"))
			se.SetEndPoint("host")
			se.SetDestination("db")
			se.SetServiceType(ServiceTypeMysql)
			se.Annotations().AppendString(AnnotationApi, "late")
		}
	})
	wg.Go(func() {
		b := &spanMessageBuilder{}
		for i := 0; i < 100; i++ {
			b.makePSpanMessage(chunk)
		}
	})
	wg.Wait()

	assert.Empty(t, se.annotations.values, "fallback not written back to the event")
	assert.Empty(t, span.annotations.values, "fallback not written back to the span")
}

// An Annotation handle taken before the end outlives the finished check in
// Annotations(), so the collector is sealed at EndSpan/EndSpanEvent: whether a
// late append rode along on the chunk otherwise depended on when the sender
// goroutine got to it.
func TestSpan_AnnotationHandleHeldPastEndIsSealed(t *testing.T) {
	span := defaultTestSpan()
	spanA := span.Annotations()
	span.NewSpanEvent("event")
	eventA := span.SpanEvent().Annotations()

	spanA.AppendString(AnnotationHttpUrl, "/rpc")
	eventA.AppendString(AnnotationArgs0, "arg")

	span.EndSpanEvent()
	eventA.AppendString(AnnotationArgs0, "late")
	assert.Len(t, span.spanEvents[0].annotations.values, 1, "event annotations")

	span.EndSpan()
	spanA.AppendString(AnnotationHttpUrl, "late")
	assert.Len(t, span.annotations.values, 1, "span annotations")
}

// EndSpan reads span.urlStat after enqueueing the final chunk, so a late
// RecordUrlStat would race that read for a stat nothing enqueues.
func TestSpan_RecordUrlStatAfterEndSpanIsNoop(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgHttpUrlStatEnable, true)
	agent := newTestAgent(cfg)
	agent.urlStatChan = make(chan *urlStat, 1)
	span := newSampledSpan(agent, "op", "/rpc")

	span.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
	span.EndSpan()
	span.RecordUrlStat(UrlStatEntry{Url: "/late", Method: "POST"})

	assert.Equal(t, "/users/{id}", span.urlStat.Url, "urlStat")
}

// Run under -race: the span level counterpart of the span event test above -
// late setters race with the sender serializing the final chunk.
func TestSpan_LateSetterConcurrentWithSenderIsRaceFree(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgHttpUrlStatEnable, true)
	agent := newTestAgent(cfg)
	agent.urlStatChan = make(chan *urlStat, 1)
	span := newSampledSpan(agent, "op", "/rpc")
	span.apiId = 0 // exercise the builder-local AnnotationApi fallback
	// Taken while the span is live: the handle survives EndSpan.
	a := span.Annotations()
	span.EndSpan()

	chunk, ok := agent.spanQueue.tryDequeue()
	if !assert.True(t, ok) {
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; i < 100; i++ {
			span.SetError(errors.New("late"))
			span.SetFailure()
			span.SetServiceType(ServiceTypeGoHttpClient)
			span.SetRpcName("late")
			span.SetRemoteAddress("late")
			span.SetEndPoint("late")
			span.SetAcceptorHost("late")
			span.SetLogging(2)
			span.Annotations().AppendString(AnnotationHttpUrl, "late")
			span.RecordUrlStat(UrlStatEntry{Url: "/late", Method: "POST"})
			a.AppendString(AnnotationHttpUrl, "late") // handle taken before the end
		}
	})
	wg.Go(func() {
		b := &spanMessageBuilder{}
		for i := 0; i < 100; i++ {
			b.makePSpanMessage(chunk)
		}
	})
	wg.Wait()

	assert.Equal(t, "/rpc", span.rpcName, "rpcName")
	assert.Equal(t, int32(0), span.err.Load(), "err")
	assert.Empty(t, span.annotations.values, "no late annotation, and no fallback written back")
	assert.Nil(t, span.urlStat, "urlStat")
}

// Concurrent EndSpan calls enqueue exactly one final chunk.
func TestSpan_ConcurrentEndSpanEnqueuesOneChunk(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	span := defaultSpan(agent)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			span.EndSpan()
		})
	}
	wg.Wait()

	assert.Equal(t, 1, agent.spanQueue.length())
}

// Unbalanced end: events left open are ended and still sent, so the converted
// PSpan keeps every sequence number that was handed out.
func TestSpan_UnclosedEventsAreEndedAndSent(t *testing.T) {
	span := defaultTestSpan()
	span.operationName = "op"
	span.NewSpanEvent("outer")
	span.NewSpanEvent("inner")
	span.EndSpan() // both events left open

	chunk, ok := span.agent.spanQueue.tryDequeue()
	if !assert.True(t, ok, "final chunk enqueued") {
		return
	}

	pspan := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpan()
	if !assert.NotNil(t, pspan, "final chunk converts to a PSpan") {
		return
	}

	seqs := make([]int32, 0, len(pspan.SpanEvent))
	for _, pse := range pspan.SpanEvent {
		seqs = append(seqs, pse.Sequence)
	}
	assert.Equal(t, []int32{0, 1}, seqs, "no sequence hole")
	assert.Equal(t, 0, span.eventStack.len(), "stack.len()")
}

// Test_isIDChars pins the byte loop to the regexp it replaced: identical
// verdicts for every one- and two-byte string, so the character class did not
// drift when idPattern was dropped.
func Test_isIDChars(t *testing.T) {
	re := regexp.MustCompile(`^[a-zA-Z0-9._\-]+$`)
	check := func(s string) {
		t.Helper()
		assert.Equal(t, re.MatchString(s), len(s) > 0 && isIDChars(s), "%q", s)
	}
	for a := 0; a < 256; a++ {
		check(string([]byte{byte(a)}))
		for b := 0; b < 256; b++ {
			check(string([]byte{byte(a), byte(b)}))
		}
	}
	for _, s := range []string{"", "한글", "é", "a\x00b", "a\r\nb", "ok-id_1.2", "a b", "a^b", "\xff\xfe"} {
		check(s)
	}
}

func BenchmarkValidateID(b *testing.B) {
	const id = "AZm7kQ2vRtYpLxNc0dHgUw" // v4 agent id shape: base64url of a UUID
	for b.Loop() {
		if !IsValidId(id, agentIDMaxLen) {
			b.Fatal("must validate")
		}
	}
}

// A parent application type that does not parse keeps the -1 UNDEFINED default
// rather than the 0 the discarded parse result would write.
func Test_span_Extract_malformedParentAppTypeKeepsDefault(t *testing.T) {
	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m: map[string]string{
		HeaderTraceId:               "t123456^12345^1",
		HeaderSpanId:                "67890",
		HeaderParentSpanId:          "123",
		HeaderParentApplicationName: "upstream",
		HeaderParentApplicationType: "not-a-number",
	}})

	assert.Equal(t, "upstream", span.parentAppName)
	assert.Equal(t, -1, span.parentAppType, "malformed type keeps the UNDEFINED default, as Java's parseShort(type, UNDEFINED) does")
}

// The warning for a peer-controlled malformed header is throttled per call
// site: a peer sending a thousand bad headers gets one line per interval, and
// the next line says how many were held back.
func Test_span_Extract_malformedHeaderWarningIsThrottled(t *testing.T) {
	var buf bytes.Buffer
	defer captureWarnLog(&buf)()
	malformedTraceIdLog = logThrottle{}

	for i := 0; i < 1000; i++ {
		span := defaultTestSpan()
		span.extractFrom(&DistributedTracingContextMap{m: map[string]string{HeaderTraceId: "not^a^traceid"}})
		span.end(span.agent)
	}
	assert.Equal(t, 1, strings.Count(buf.String(), "malformed trace id header"), buf.String())

	malformedTraceIdLog.next.Store(0) // the interval elapses
	span := defaultTestSpan()
	span.extractFrom(&DistributedTracingContextMap{m: map[string]string{HeaderTraceId: "not^a^traceid"}})
	span.end(span.agent)
	assert.Equal(t, 2, strings.Count(buf.String(), "malformed trace id header"))
	assert.Contains(t, buf.String(), "(999 similar line(s) suppressed)")
}

// Goroutine-sharing detection must not change the call stack: an event
// started from another goroutine is still recorded, and the shape of the
// trace is the same whether or not debug logging is on.
func Test_span_NewSpanEvent_sharedGoroutineKeepsTheCallStack(t *testing.T) {
	for _, level := range []logrus.Level{logrus.WarnLevel, logrus.DebugLevel} {
		var buf bytes.Buffer
		restore := captureLogAt(&buf, level)
		sharedGoroutineLog = logThrottle{}

		span := defaultTestSpan()
		span.NewSpanEvent("parent")
		done := make(chan struct{})
		go func() {
			defer close(done)
			span.NewSpanEvent("from another goroutine")
			span.EndSpanEvent()
		}()
		<-done
		span.EndSpanEvent()

		assert.Equal(t, int32(2), span.eventSequence.Load(), "both events recorded at level %s", level)
		assert.Equal(t, int32(1), span.eventDepth.Load(), "stack balanced at level %s", level)
		if goIdOffset > 0 {
			assert.Contains(t, buf.String(), "shared by more than one goroutine", "detection runs at level %s", level)
		}
		restore()
	}
}

// After EndSpan the final PSpan is already queued. A late event pair must not
// cut a non-final chunk behind it (protocol violation once spanEventChunkSize
// of them accumulate), must not advance eventSequence past the range the
// PSpan declared, and must not register API metadata no span carries.
func TestSpan_LifecycleStopsAtEndSpan(t *testing.T) {
	span := defaultTestSpan()
	span.NewSpanEvent("t").EndSpanEvent()
	span.EndSpan()

	queued := span.agent.spanQueue.length()
	seq := span.eventSequence.Load()
	metas := len(span.agent.metaChan)

	for i := 0; i < 25; i++ {
		span.NewSpanEvent("late").EndSpanEvent()
	}
	assert.Equal(t, queued, span.agent.spanQueue.length(), "no chunk after the final one")
	assert.Equal(t, seq, span.eventSequence.Load(), "eventSequence frozen")
	assert.Equal(t, metas, len(span.agent.metaChan), "no api meta for dropped events")
	assert.Equal(t, 0, span.eventStack.len(), "nothing pushed")

	m := map[string]string{}
	span.Inject(&DistributedTracingContextMap{m})
	assert.Empty(t, m, "Inject writes no headers after EndSpan")

	assert.Equal(t, NoopTracer(), span.NewGoroutineTracer(), "async span after EndSpan is noop")
}

// Regression: EndSpan sets finished and then ends the leftover unclosed events
// through the same path. They must still land in the final chunk.
func TestSpan_EndSpanKeepsLeftoverEventsInFinalChunk(t *testing.T) {
	span := defaultTestSpan()
	for _, n := range []string{"a", "b", "c"} {
		span.NewSpanEvent(n)
	}
	span.EndSpan()

	chunk, ok := span.agent.spanQueue.tryDequeue()
	assert.True(t, ok, "final chunk enqueued")
	assert.True(t, chunk.final, "final")
	assert.Len(t, chunk.eventChunk, 3, "leftover events recorded")
	_, more := span.agent.spanQueue.tryDequeue()
	assert.False(t, more, "exactly one chunk")
}

// The async span's own goroutine event is ended by EndSpan after finished is
// set; it must still reach the final chunk.
func TestSpan_AsyncEndSpanKeepsItsEvent(t *testing.T) {
	parent := defaultTestSpan()
	parent.NewSpanEvent("t")
	async := parent.NewGoroutineTracer().(*span)
	async.NewSpanEvent("work").EndSpanEvent()
	async.EndSpan()

	chunk, ok := async.agent.spanQueue.tryDequeue()
	assert.True(t, ok, "final chunk enqueued")
	assert.True(t, chunk.final, "final")
	assert.Len(t, chunk.eventChunk, 2, "work event and the async goroutine event")
}

// overflowedSpan returns a span at max depth 3 holding four live events (max+1
// levels are recorded) and one overflow placeholder.
func overflowedSpan() *span {
	config := defaultConfig()
	config.Set(CfgSpanMaxCallStackDepth, 3)
	s := testSpanWithConfig(config)
	for i := 0; i < 5; i++ {
		s.NewSpanEvent("t")
	}
	s.overflowSe.SetDestination("my-cluster")
	return s
}

func Test_span_EndSpanEvent_ConcurrentOverflowFloorsAtZero(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := overflowedSpan()
		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Go(func() {
				s.EndSpanEvent()
			})
		}
		wg.Wait()
		assert.GreaterOrEqual(t, s.eventOverflow.Load(), int32(0), "eventOverflow")
		assert.Equal(t, "", s.overflowSe.destination(), "destination cleared")
	}
}

// A span may be driven from several goroutines of one call stack, which this
// agent allows on purpose. The (sequence, depth) pair is reserved atomically,
// so however those calls interleave every recorded event carries a sequence of
// its own: a duplicate PSpanEvent.sequence is not a blurred call tree, it is
// one the collector cannot rebuild. Limits and chunk size are raised past the
// event count so nothing is refused for overflow and everything lands in the
// final chunk.
func Test_span_NewSpanEvent_ConcurrentSequencesAreUnique(t *testing.T) {
	const events = 200

	config := defaultConfig()
	config.Set(CfgSpanMaxCallStackDepth, events+1)
	config.Set(CfgSpanMaxCallStackSequence, events+1)
	config.Set(CfgSpanEventChunkSize, events+1)
	s := testSpanWithConfig(config)

	var wg sync.WaitGroup
	for i := 0; i < events; i++ {
		wg.Go(func() {
			s.NewSpanEvent("concurrent")
			s.EndSpanEvent()
		})
	}
	wg.Wait()

	require.Equal(t, int32(0), s.eventOverflow.Load(), "no event refused")
	require.Equal(t, int32(1), s.eventDepth.Load(), "stack balanced")
	require.Equal(t, 0, s.eventStack.len(), "stack drained")
	require.Len(t, s.spanEvents, events, "every event recorded")

	seen := make(map[int32]bool, events)
	for _, se := range s.spanEvents {
		assert.False(t, seen[se.sequence], "sequence %d handed out twice", se.sequence)
		seen[se.sequence] = true
	}
	for want := int32(0); want < events; want++ {
		assert.True(t, seen[want], "sequence %d missing", want)
	}
}

func Test_span_EndSpanEvent_OverflowNeverGoesNegative(t *testing.T) {
	s := overflowedSpan()
	assert.Equal(t, int32(1), s.eventOverflow.Load(), "eventOverflow")

	s.EndSpanEvent()
	assert.Equal(t, int32(0), s.eventOverflow.Load(), "eventOverflow")
	assert.Equal(t, "", s.overflowSe.destination(), "destination cleared")
	assert.Equal(t, 4, s.eventStack.len(), "stack.len()")

	// A new overflow must land on 1, not 0: its end below then consumes the
	// placeholder instead of popping the live ancestor.
	s.NewSpanEvent("t")
	assert.Equal(t, int32(1), s.eventOverflow.Load(), "eventOverflow")
	s.EndSpanEvent()
	assert.Equal(t, int32(0), s.eventOverflow.Load(), "eventOverflow")
	assert.Equal(t, 4, s.eventStack.len(), "stack.len()")
	assert.Equal(t, int32(5), s.eventDepth.Load(), "eventDepth")
}

func Test_spanEvent_end_Idempotent(t *testing.T) {
	s := testSpanWithConfig(defaultConfig())
	s.NewSpanEvent("t")
	se, _ := s.eventStack.pop()
	se.end()
	se.end()
	assert.Equal(t, int32(1), s.eventDepth.Load(), "eventDepth")
}

// An error recorded on a span event past the call stack limit still fails the
// transaction, unless Span.IgnoreErrors matches it. Nothing is recorded on the
// event.
func TestOverflowSpanEvent_SetErrorMarksSpanFailed(t *testing.T) {
	tests := []struct {
		name    string
		rules   []string
		wantErr int32
	}{
		{"fails the span", nil, int32(ErrorCategoryException)},
		{"Span.IgnoreErrors keeps the span ok", []string{"*errors.errorString:boom"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := NewConfig(WithAppName("overflowErrApp"), WithSpanIgnoreErrors(tt.rules...))
			assert.NoError(t, err)
			cfg.Set(CfgSpanMaxCallStackDepth, 1) // clamped to minEventDepth
			cfg.Set(CfgHttpUrlStatEnable, true)
			agent := newTestAgent(cfg)
			agent.urlStatChan = make(chan *urlStat, 1)
			span := newSampledSpan(agent, "op", "/rpc")
			span.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
			for span.eventOverflow.Load() == 0 {
				span.NewSpanEvent("t")
			}

			se := span.SpanEvent()
			_, ok := se.(*overflowSpanEvent)
			assert.True(t, ok, "overflowSpanEvent")
			se.SetError(errors.New("boom"))
			span.EndSpan()

			assert.Equal(t, tt.wantErr, span.err.Load(), "span.err")
			stat := <-agent.urlStatChan
			assert.Equal(t, int(tt.wantErr), stat.statusErr, "urlStat.statusErr")
			// Nothing lands on the overflowed event or the span's own error fields.
			assert.Equal(t, int32(0), span.errorFuncId, "span.errorFuncId")
			assert.Equal(t, "", span.errorString, "span.errorString")
			assert.Empty(t, span.errorChains, "errorChains")
			// The events have to be read off the enqueued chunk, which is what
			// goes on the wire: newEventChunk hands span.spanEvents to the
			// final chunk and leaves an empty slice behind, so ranging over
			// span.spanEvents here would assert on nothing.
			chunk, ok := agent.spanQueue.tryDequeue()
			require.True(t, ok, "final chunk enqueued")
			require.NotEmpty(t, chunk.eventChunk, "the events must be asserted on, not an emptied slice")
			for _, ev := range chunk.eventChunk {
				assert.Equal(t, int32(0), ev.errorFuncId, "event errorFuncId")
				assert.Empty(t, ev.annotations.values, "event annotations")
			}
		})
	}
}

// After EndSpan the overflow recorder drops the write like every other setter.
func TestOverflowSpanEvent_SetErrorAfterEndSpanIsNoop(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgSpanMaxCallStackDepth, 1)
	span := testSpanWithConfig(cfg)
	for span.eventOverflow.Load() == 0 {
		span.NewSpanEvent("t")
	}
	se := span.SpanEvent()
	span.EndSpan()
	se.SetError(errors.New("late"))
	assert.Equal(t, int32(0), span.err.Load(), "err")
}

// An async span is serialized as a PSpanChunk, which has no err field, so a
// failure recorded on it must reach the root span's PSpan.err and URL stat.
func TestSpan_AsyncErrorFailsTheTraceRoot(t *testing.T) {
	tests := []struct {
		name string
		// wantErr is the category the recorded failure carries: an error is an
		// exception wherever it was recorded, and a SetFailure that names no
		// category is the unknown cause.
		wantErr int32
		record  func(async Tracer)
	}{
		{"span SetError", int32(ErrorCategoryException), func(a Tracer) { a.Span().SetError(errors.New("boom")) }},
		{"span SetFailure", int32(ErrorCategoryUnknown), func(a Tracer) { a.Span().SetFailure() }},
		{"span event SetError", int32(ErrorCategoryException), func(a Tracer) {
			a.NewSpanEvent("work").SpanEvent().SetError(errors.New("boom"))
			a.EndSpanEvent()
		}},
		{"nested async span event SetError", int32(ErrorCategoryException), func(a Tracer) {
			a.NewSpanEvent("work")
			nested := a.NewGoroutineTracer()
			nested.NewSpanEvent("deep").SpanEvent().SetError(errors.New("boom"))
			nested.EndSpanEvent()
			nested.EndSpan()
			a.EndSpanEvent()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := NewConfig(WithAppName("asyncErrApp"))
			assert.NoError(t, err)
			cfg.Set(CfgHttpUrlStatEnable, true)
			agent := newTestAgent(cfg)
			agent.urlStatChan = make(chan *urlStat, 1)
			root := newSampledSpan(agent, "op", "/rpc")
			root.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
			root.NewSpanEvent("fork")

			async := root.NewGoroutineTracer()
			tt.record(async)
			async.EndSpan()
			for {
				// drain the async chunks; the root's final chunk is enqueued last
				if _, ok := agent.spanQueue.tryDequeue(); !ok {
					break
				}
			}

			root.EndSpanEvent()
			root.EndSpan()

			chunk, ok := agent.spanQueue.tryDequeue()
			if !assert.True(t, ok, "root final chunk") {
				return
			}
			pspan := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpan()
			assert.NotNil(t, pspan, "root chunk converts to a PSpan")
			assert.Equal(t, tt.wantErr, pspan.Err, "PSpan.err")
			assert.Equal(t, int(tt.wantErr), (<-agent.urlStatChan).statusErr, "urlStat.statusErr")
			// Only the flag travels; the message stays on the recording span.
			assert.Equal(t, "", root.errorString, "root.errorString")
		})
	}
}

// A goroutine tracer goes out as a PSpanChunk, which carries neither the
// logging flag nor a span-level exception: SetLogging lands on the root's
// PSpan, and Span().SetError on the Goroutine Invocation event the chunk
// carries, instead of on fields no message sends.
func TestSpan_AsyncSpanLevelWritesReachTheWire(t *testing.T) {
	cfg, err := NewConfig(WithAppName("asyncSpanLevelApp"))
	assert.NoError(t, err)
	agent := newTestAgent(cfg)
	root := newSampledSpan(agent, "op", "/rpc")
	root.NewSpanEvent("fork")

	async := root.NewGoroutineTracer()
	async.Span().SetLogging(Logged)
	async.Span().SetError(errors.New("boom"))
	async.EndSpan()

	chunk, ok := agent.spanQueue.tryDequeue()
	if !assert.True(t, ok, "async chunk") {
		return
	}
	pchunk := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpanChunk()
	if !assert.NotNil(t, pchunk) || !assert.NotEmpty(t, pchunk.SpanEvent) {
		return
	}
	invocation := pchunk.SpanEvent[0]
	assert.Equal(t, int32(ServiceTypeAsync), invocation.ServiceType, "the Goroutine Invocation event")
	assert.Equal(t, "boom", invocation.GetExceptionInfo().GetStringValue().GetValue(), "span-level error message")

	root.EndSpanEvent()
	root.EndSpan()
	chunk, ok = agent.spanQueue.tryDequeue()
	if !assert.True(t, ok, "root final chunk") {
		return
	}
	pspan := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpan()
	if !assert.NotNil(t, pspan) {
		return
	}
	assert.Equal(t, int32(Logged), pspan.LoggingTransactionInfo, "logging flag on the root")
	assert.Equal(t, int32(ErrorCategoryException), pspan.Err, "the failure still fails the root")
	assert.Nil(t, pspan.ExceptionInfo, "the message stays on the goroutine's event")
}

// Known limit: the root's final chunk is sent at its own EndSpan, so a child
// that fails after the root has ended is not reflected in PSpan.err or the URL
// stat.
func TestSpan_AsyncErrorAfterRootEndIsNotReported(t *testing.T) {
	cfg, err := NewConfig(WithAppName("asyncLateErrApp"))
	assert.NoError(t, err)
	cfg.Set(CfgHttpUrlStatEnable, true)
	agent := newTestAgent(cfg)
	agent.urlStatChan = make(chan *urlStat, 1)
	root := newSampledSpan(agent, "op", "/rpc")
	root.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})
	root.NewSpanEvent("fork")
	async := root.NewGoroutineTracer()
	root.EndSpanEvent()
	root.EndSpan()

	chunk, ok := agent.spanQueue.tryDequeue()
	if !assert.True(t, ok, "root final chunk") {
		return
	}

	// The sender serializes the chunk; whatever it reads then is on the wire.
	pspan := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpan()
	if !assert.NotNil(t, pspan) {
		return
	}

	async.Span().SetError(errors.New("late"))
	async.EndSpan()

	assert.Equal(t, int32(0), pspan.Err, "PSpan.err was read before the late failure")
	assert.Equal(t, 0, (<-agent.urlStatChan).statusErr, "urlStat.statusErr")
	assert.Equal(t, int32(ErrorCategoryException), root.err.Load(), "the flag lands on the root, only too late")
}

// SQL.ErrorCount adds up across the async spans of one trace and flags the root.
func TestSpan_AsyncSQLCountFailsTheTraceRoot(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgSQLErrorCount, 3)
	root := testSpanWithConfig(cfg)
	root.NewSpanEvent("fork")
	async := root.NewGoroutineTracer().(*span)

	newSpanEvent(root, "query").SetSQL("SELECT 1", "")
	newSpanEvent(async, "query").SetSQL("SELECT 1", "")
	assert.Equal(t, int32(0), root.err.Load(), "below limit")
	newSpanEvent(async, "query").SetSQL("SELECT 1", "")

	assert.Equal(t, int32(3), root.sqlCount.Load(), "root sqlCount")
	assert.Equal(t, int32(0), async.sqlCount.Load(), "async sqlCount")
	assert.Equal(t, int32(ErrorCategorySql), root.err.Load(), "root err")
	assert.Equal(t, int32(0), async.err.Load(), "async err")
}

// EndSpanEvent reads eventOverflow before recover(), and endSpanEvent reads it
// again in the CAS loop. A placeholder raised between the two reads sends an
// already-captured panic down the overflow path, where it is re-raised.
func TestSpan_EndSpanEventOverflowRepanicsRecovered(t *testing.T) {
	span := defaultTestSpan()
	span.eventOverflow.Store(1)

	var got any
	func() {
		defer func() { got = recover() }()
		span.endSpanEvent("sentinel")
	}()

	assert.Equal(t, "sentinel", got, "captured panic re-raised, not swallowed")
	assert.Equal(t, int32(0), span.eventOverflow.Load(), "placeholder still consumed")
	assert.Equal(t, "", span.overflowSe.destinationId.Load(), "destinationId cleared")
}

// ========== Error category (PSpan.err) ==========

// PSpan.err is a bitmask of ErrorCategory, not a boolean: each cause ORs its own
// bit into the shared error code, so a transaction that failed for several
// reasons reports all of them. A flat 1 means an unclassified failure.
func TestSpan_ErrorCategoryPerCause(t *testing.T) {
	boom := errors.New("boom")

	tests := []struct {
		name    string
		record  func(s *span)
		wantErr int32
	}{
		{"an exception", func(s *span) { s.SetError(boom) },
			int32(ErrorCategoryException)},
		{"an exception on a span event", func(s *span) { newSpanEvent(s, "query").SetError(boom) },
			int32(ErrorCategoryException)},
		{"a failing http status", func(s *span) { s.SetFailure(ErrorCategoryHttpStatus) },
			int32(ErrorCategoryHttpStatus)},
		{"a failure whose cause is not named", func(s *span) { s.SetFailure() },
			int32(ErrorCategoryUnknown)},
		// The point of a mask over a flag: a request that threw and returned
		// 5xx reports both causes, in either recording order.
		{"an exception and a failing status", func(s *span) {
			s.SetError(boom)
			s.SetFailure(ErrorCategoryHttpStatus)
		}, int32(ErrorCategoryException | ErrorCategoryHttpStatus)},
		{"a failing status and an exception", func(s *span) {
			s.SetFailure(ErrorCategoryHttpStatus)
			s.SetError(boom)
		}, int32(ErrorCategoryHttpStatus | ErrorCategoryException)},
		// Re-marking a cause must neither double-count nor clear anything: the
		// mask only ever gains bits.
		{"the same causes twice", func(s *span) {
			s.SetFailure(ErrorCategoryHttpStatus)
			s.SetError(boom)
			s.SetFailure(ErrorCategoryHttpStatus)
			s.SetError(errors.New("again"))
		}, int32(ErrorCategoryHttpStatus | ErrorCategoryException)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			tt.record(span)
			assert.Equal(t, tt.wantErr, span.err.Load(), "span.err")
		})
	}
}

// Span.ErrorMarkExclude: a category outside the enabled set masks nothing at
// all, so "a 5xx is not a transaction failure" becomes expressible without
// giving up exception marking. The status annotation the plugin records is
// untouched; only the verdict is dropped.
func TestSpan_ErrorMarkExcludeLeavesAFailingStatusUnmarked(t *testing.T) {
	cfg, err := NewConfig(WithAppName("markExcludeApp"), WithSpanErrorMarkExclude("http-status"))
	require.NoError(t, err)
	defer cfg.Close()
	cfg.Set(CfgHttpUrlStatEnable, true)
	agent := newTestAgent(cfg)
	agent.urlStatChan = make(chan *urlStat, 1)
	span := newSampledSpan(agent, "op", "/rpc")
	span.RecordUrlStat(UrlStatEntry{Url: "/users/{id}", Method: "GET"})

	span.SetFailure(ErrorCategoryHttpStatus)
	assert.Equal(t, int32(0), span.err.Load(), "an excluded cause must not fail the transaction")
	// The URL statistics failure flag is driven by the same verdict, or the
	// scatter chart and the URL failed histogram would disagree about the same
	// request.
	assert.Equal(t, int32(0), span.statusErr.Load(), "statusErr")

	span.EndSpan()
	assert.Equal(t, 0, (<-agent.urlStatChan).statusErr, "urlStat.statusErr")
}

// Excluding one cause must not disarm the others.
func TestSpan_ErrorMarkExcludeStillMarksTheOtherCauses(t *testing.T) {
	cfg, err := NewConfig(WithAppName("markExcludeApp"), WithSpanErrorMarkExclude("http-status"))
	require.NoError(t, err)
	defer cfg.Close()
	span := testSpanWithConfig(cfg)

	span.SetFailure(ErrorCategoryHttpStatus)
	span.SetError(errors.New("boom"))

	assert.Equal(t, int32(ErrorCategoryException), span.err.Load(), "only the excluded cause is dropped")
}

// An unsampled request feeds the same URL statistics, so an excluded cause has
// to leave it a success there too - otherwise the URL failed histogram would
// depend on the sampling decision.
func TestNoopSpan_ErrorMarkExcludeKeepsTheUnsampledRequestSuccessful(t *testing.T) {
	cfg, err := NewConfig(WithAppName("markExcludeApp"),
		WithSpanErrorMarkExclude("http-status", "exception"))
	require.NoError(t, err)
	defer cfg.Close()
	span := newUnSampledSpan(newTestAgent(cfg), "/rpc")
	defer span.EndSpan()

	span.SetFailure(ErrorCategoryHttpStatus)
	span.SetError(errors.New("boom"))
	assert.Equal(t, int32(0), span.statusErr.Load(), "both causes are excluded")

	// The unknown cause is never excluded, so it still fails the request.
	span.SetFailure()
	assert.Equal(t, int32(1), span.statusErr.Load(), "statusErr")
}

// Inject on one goroutine while another ends the peeked event: once ended the
// event is appended to a chunk and read by the sender, so Inject must not
// write nextSpanId/endPoint into it. Under -race the reader here stands in for
// the sender goroutine. The header carries either the event's id or the
// span-level fallback, never a torn one.
func Test_span_Inject_ConcurrentEndSpanEvent(t *testing.T) {
	for i := 0; i < 300; i++ {
		s := defaultTestSpan()
		s.NewSpanEvent("t")
		se, _ := s.eventStack.peek()
		se.SetDestination("dest")

		m := make(map[string]string)
		var wg sync.WaitGroup
		wg.Go(func() {
			s.Inject(&DistributedTracingContextMap{m})
		})
		var seenNext int64
		var seenEndPoint string
		wg.Go(func() {
			s.EndSpanEvent()
			seenNext, seenEndPoint = se.nextSpanId, se.endPoint // the sender's read
		})
		wg.Wait()

		got, err := strconv.ParseInt(m[HeaderSpanId], 10, 64)
		assert.NoError(t, err)
		if se.nextSpanId != noneSpanId {
			assert.Equal(t, se.nextSpanId, got, "linked: header carries the event's next span id")
			assert.Equal(t, "dest", se.endPoint)
		} else {
			assert.NotEqual(t, int64(0), got, "unlinked: span-level fallback id")
		}
		_, _ = seenNext, seenEndPoint
	}
}

// SetError on other goroutines while EndSpan takes the error chains: the
// append runs under errorChainsLock, so the take must too. Chains recorded
// before the end are handed to the exception meta intact, and a chain that
// lost the race is dropped whole rather than appended to a slice being sent.
func Test_span_EndSpan_ConcurrentSetError(t *testing.T) {
	config := defaultConfig()
	config.Set(CfgErrorTraceCallStack, true)
	for i := 0; i < 300; i++ {
		s := testSpanWithConfig(config)
		events := make([]*spanEvent, 4)
		for g := range events {
			s.NewSpanEvent("t")
			events[g], _ = s.eventStack.peek()
		}

		var wg sync.WaitGroup
		for g, se := range events {
			wg.Go(func() {
				se.SetError(fmt.Errorf("boom %d", g))
			})
		}
		wg.Go(func() {
			s.EndSpan()
		})
		wg.Wait()

		s.errorChainsLock.Lock()
		assert.Nil(t, s.errorChains, "taken by EndSpan")
		s.errorChainsLock.Unlock()
		assert.False(t, s.canAddErrorChain(), "no further chains after EndSpan")
	}
}

// An async span's own event is legitimately open at EndSpan. Popping the top
// first ended a still-open child in the root's place and then reported the
// root as the unclosed one. Everything left is ended together, and only what
// exceeds the one expected open event is reported. Both events land in the
// final chunk.
func TestSpan_AsyncEndSpanCountsOnlyTheRealLeftovers(t *testing.T) {
	var buf bytes.Buffer
	restore := captureLogAt(&buf, logrus.WarnLevel)
	defer restore()

	unclosedEventLog = logThrottle{}
	parent := defaultTestSpan()
	parent.NewSpanEvent("t")
	async := parent.NewGoroutineTracer().(*span)
	async.NewSpanEvent("child-left-open")
	async.EndSpan()

	assert.Contains(t, buf.String(), "1 unclosed event(s)", "the child, not the async root")
	chunk, ok := async.agent.spanQueue.tryDequeue()
	require.True(t, ok)
	assert.Len(t, chunk.eventChunk, 2, "child and the async event")

	// A balanced async span reports nothing.
	buf.Reset()
	unclosedEventLog = logThrottle{}
	balanced := parent.NewGoroutineTracer().(*span)
	balanced.NewSpanEvent("work").EndSpanEvent()
	balanced.EndSpan()
	assert.NotContains(t, buf.String(), "unclosed event")
}

// ===========================================================================
// Locked invariants - behaviour pinned against the Java and C++ agents. The
// cross-agent rationale and references live in doc/development.md.
// ===========================================================================

// profiler.callstack.max.depth=64, profiler.callstack.max.sequence=5000,
// profiler.io.buffering.buffersize=20 (DefaultInstrumentConfig, pinpoint-root.config).
func Test_SpanEventLimitDefaults(t *testing.T) {
	assert.Equal(t, 64, defaultEventDepth, "Java profiler.callstack.max.depth")
	assert.Equal(t, 5000, defaultEventSequence, "Java profiler.callstack.max.sequence")
	assert.Equal(t, 20, defaultEventChunkSize, "Java profiler.io.buffering.buffersize")
}

// Test_SpanEventLimitFloors locks floors so a misconfigured
// limit cannot make the call stack unusable.
func Test_SpanEventLimitFloors(t *testing.T) {
	assert.Equal(t, 2, minEventDepth, "C++ defaults MIN_SPAN_MAX_EVENT_DEPTH")
	assert.Equal(t, 4, minEventSequence, "C++ defaults MIN_SPAN_MAX_EVENT_SEQUENCE")
}

// assertContiguousRange reports that got is a permutation of
// base..base+len(got)-1: every position handed out exactly once, with no gap.
func assertContiguousRange(t *testing.T, got []int32, base int32, what string) {
	t.Helper()

	seen := make(map[int32]bool, len(got))
	for _, v := range got {
		assert.False(t, seen[v], "%s %d handed out twice", what, v)
		seen[v] = true
	}
	for i := 0; i < len(got); i++ {
		assert.True(t, seen[base+int32(i)], "%s %d missing from the reserved range", what, base+int32(i))
	}
}

// Test_SpanEventPositionIsReservedAtomically locks atomic
// (sequence, depth) reservations. A span may be driven from several
// goroutines, and duplicate PSpanEvent sequences cannot be reconstructed by
// the collector.
//
// Test_span_NewSpanEvent_ConcurrentSequencesAreUnique already locks the
// sequence half through NewSpanEvent. The complementary property
// locked here is the primitive itself, and that the depth counter carries the
// same guarantee: under concurrency both coordinates come back unique and
// contiguous, so a pair is never handed out twice and never leaves a hole.
func Test_SpanEventPositionIsReservedAtomically(t *testing.T) {
	const reservations = 256

	sp := newSampledSpan(newTestAgent(defaultConfig()), "op", "/rpc")
	sequences := make([]int32, reservations)
	depths := make([]int32, reservations)

	var wg sync.WaitGroup
	for i := 0; i < reservations; i++ {
		wg.Go(func() {
			sequences[i], depths[i] = sp.reserveEventPosition()
		})
	}
	wg.Wait()

	// eventSequence starts at 0 and eventDepth at 1 (defaultSpan), so the
	// first event of a span is sequence 0 at depth 1 however the calls
	// interleave.
	assertContiguousRange(t, sequences, 0, "sequence")
	assertContiguousRange(t, depths, 1, "depth")

	// The counters are left where the reservations put them, so the next
	// event continues the range instead of reusing a position.
	assert.Equal(t, int32(reservations), sp.eventSequence.Load())
	assert.Equal(t, int32(reservations)+1, sp.eventDepth.Load())
}

func testSpanEvent(sequence, depth int32, startTime int64) *spanEvent {
	return &spanEvent{sequence: sequence, depth: depth, startTime: startTime}
}

// Test_ChunkKeyTimeAndStartElapsed locks the two time values a chunk carries:
// the final chunk keys off the span's start time (an async one off an earlier
// fixed first event), a non-final chunk off its first event, and every
// startElapsed is the delta to the previous event (to keyTime for the first).
func Test_ChunkKeyTimeAndStartElapsed(t *testing.T) {
	spanStart := time.UnixMilli(1_000)

	t.Run("final chunk keys off the span start time", func(t *testing.T) {
		chunk := &spanChunk{
			span:       &span{requestStats: requestStats{startTime: spanStart}},
			eventChunk: []*spanEvent{testSpanEvent(0, 1, 1_050), testSpanEvent(1, 2, 1_120)},
			final:      true,
		}
		chunk.optimizeSpanEvents()

		assert.Equal(t, spanStart.UnixMilli(), chunk.keyTime)
		assert.Equal(t, int64(50), chunk.eventChunk[0].startElapsed, "first event is relative to keyTime")
		assert.Equal(t, int64(70), chunk.eventChunk[1].startElapsed, "later events are relative to the previous event")
	})

	t.Run("final async chunk keys off an event fixed before its start", func(t *testing.T) {
		chunk := &spanChunk{
			span:       &span{requestStats: requestStats{startTime: spanStart}, asyncId: 1},
			eventChunk: []*spanEvent{testSpanEvent(0, 1, 900), testSpanEvent(1, 2, 900)},
			final:      true,
		}
		chunk.optimizeSpanEvents()

		assert.Equal(t, int64(900), chunk.keyTime)
		assert.Equal(t, int64(0), chunk.eventChunk[0].startElapsed, "no negative start for the first event")
		assert.Equal(t, int64(0), chunk.eventChunk[1].startElapsed)
	})

	t.Run("non-final chunk keys off its first event", func(t *testing.T) {
		chunk := &spanChunk{
			span:       &span{requestStats: requestStats{startTime: spanStart}},
			eventChunk: []*spanEvent{testSpanEvent(0, 1, 1_050), testSpanEvent(1, 2, 1_120)},
			final:      false,
		}
		chunk.optimizeSpanEvents()

		assert.Equal(t, int64(1_050), chunk.keyTime)
		assert.Equal(t, int64(0), chunk.eventChunk[0].startElapsed)
		assert.Equal(t, int64(70), chunk.eventChunk[1].startElapsed)
	})
}

// Test_ChunkSortsBySequence locks that a chunk is ordered by sequence before
// it is sent: keyTime and the startElapsed and depth deltas are only correct
// on a sorted chunk.
func Test_ChunkSortsBySequence(t *testing.T) {
	chunk := &spanChunk{
		span:       &span{requestStats: requestStats{startTime: time.UnixMilli(1_000)}},
		eventChunk: []*spanEvent{testSpanEvent(2, 1, 1_300), testSpanEvent(0, 1, 1_100), testSpanEvent(1, 1, 1_200)},
		final:      false,
	}
	chunk.optimizeSpanEvents()

	got := make([]int32, 0, len(chunk.eventChunk))
	for _, se := range chunk.eventChunk {
		got = append(got, se.sequence)
	}
	assert.Equal(t, []int32{0, 1, 2}, got)
	assert.Equal(t, int64(1_100), chunk.keyTime, "keyTime is the first event after sorting")
}

// Test_ChunkSnapshotsEndPoint locks that a chunk copies the
// span's endPoint when it is cut. The sender serializes a non-final chunk while
// the span is still live on the request goroutine, so reading it back off the
// span there would race with SetEndPoint.
func Test_ChunkSnapshotsEndPoint(t *testing.T) {
	sp := &span{requestStats: requestStats{startTime: time.UnixMilli(1_000)}}
	sp.endPoint = "before"
	sp.cfg = &configSnapshot{spanEventChunkSize: defaultEventChunkSize}

	chunk := sp.newEventChunk(false)
	sp.endPoint = "after"

	assert.Equal(t, "before", chunk.endPoint, "the chunk must carry the endPoint it was cut with")
}

// Test_ChunkDepthCompression is the depth half of
// GrpcSpanProcessorV2: an event at the same depth as its predecessor is sent
// with depth 0, which the collector reads as "same as previous".
func Test_ChunkDepthCompression(t *testing.T) {
	chunk := &spanChunk{
		span:       &span{requestStats: requestStats{startTime: time.UnixMilli(1_000)}},
		eventChunk: []*spanEvent{testSpanEvent(0, 2, 1_100), testSpanEvent(1, 2, 1_200), testSpanEvent(2, 3, 1_300)},
		final:      false,
	}
	chunk.optimizeSpanEvents()

	assert.Equal(t, int32(2), chunk.eventChunk[0].depth, "the first event always carries its real depth")
	assert.Equal(t, int32(0), chunk.eventChunk[1].depth, "same depth as the previous event compresses to 0")
	assert.Equal(t, int32(3), chunk.eventChunk[2].depth, "a change is sent explicitly")
}

// Span ID -1 and async ID 0 mean "absent", so generated IDs must skip them.
func Test_Sentinels(t *testing.T) {
	assert.Equal(t, int64(-1), int64(noneSpanId), "Java SpanId.NULL")
	assert.Equal(t, int32(0), int32(noneAsyncId), "Java: asyncId 0 means no async context")
}

// Test_PropagationHeaderNames locks all ten header names: a misspelled one
// breaks propagation across a process boundary, with no error anywhere.
func Test_PropagationHeaderNames(t *testing.T) {
	assert.Equal(t, "Pinpoint-TraceID", HeaderTraceId)
	assert.Equal(t, "Pinpoint-SpanID", HeaderSpanId)
	assert.Equal(t, "Pinpoint-pSpanID", HeaderParentSpanId)
	assert.Equal(t, "Pinpoint-Sampled", HeaderSampled)
	assert.Equal(t, "Pinpoint-Flags", HeaderFlags)
	assert.Equal(t, "Pinpoint-pAppName", HeaderParentApplicationName)
	assert.Equal(t, "Pinpoint-pAppType", HeaderParentApplicationType)
	assert.Equal(t, "Pinpoint-pAppNamespace", HeaderParentApplicationNamespace)
	assert.Equal(t, "Pinpoint-pServiceName", HeaderParentServiceName)
	assert.Equal(t, "Pinpoint-Host", HeaderHost)
}

// Test_ParentAppTypeDefaultsToUndefined locks the parent
// application type recorded when Pinpoint-pAppName arrives without a
// parseable Pinpoint-pAppType: -1, ServiceType.UNDEFINED, which
// ServerRequestRecorder.recordParentInfo produces through
// NumberUtils.parseShort(type, ServiceType.UNDEFINED.getCode()). Defaulting to
// 1 (UNKNOWN) instead would name a real service type, which the server map draws
// as a node of that type.
func Test_ParentAppTypeDefaultsToUndefined(t *testing.T) {
	assert.Equal(t, -1, defaultTestSpan().parentAppType, "a fresh span")

	// Out of a short's range, as Java's parseShort rejects it: a wider parse
	// cut 4294969096 to 1800, the Go service type.
	for _, typ := range []string{"", "abc", "40000", "4294969096"} {
		span := defaultTestSpan()
		m := map[string]string{
			HeaderTraceId:               "t123456^12345^1",
			HeaderSpanId:                "67890",
			HeaderParentSpanId:          "123",
			HeaderParentApplicationName: "upstream",
		}
		if typ != "" {
			m[HeaderParentApplicationType] = typ
		}
		span.extractFrom(&DistributedTracingContextMap{m})
		assert.Equal(t, "upstream", span.parentAppName)
		assert.Equal(t, -1, span.parentAppType, "pAppType %q", typ)
	}
}

// Pinpoint-Flags is parsed to the 32 bits of PSpan.Flag. A wider value was
// cut on the wire while Inject passed the full one downstream; it is dropped
// like an unparseable one.
func Test_span_Extract_flagsWidth(t *testing.T) {
	for _, tt := range []struct {
		header string
		want   int
	}{
		{"1", 1},
		{"-1", -1},
		{"not-a-number", 0},
		{"4294967297", 0},
	} {
		span := defaultTestSpan()
		span.extractFrom(&DistributedTracingContextMap{m: map[string]string{
			HeaderTraceId:      "t123456^12345^1",
			HeaderSpanId:       "67890",
			HeaderParentSpanId: "123",
			HeaderFlags:        tt.header,
		}})
		assert.Equal(t, tt.want, span.flags, "flags %q", tt.header)
	}
}

// Test_ExcludedCategoryRecordsNothing locks the recorder half:
// a category the operator removed records nothing at all - not the category
// bit, and not an ErrorCategoryUnknown fallback either. markSpanError is the
// single point that writes span.err, and it applies the mask only when the
// category is enabled.
func Test_ExcludedCategoryRecordsNothing(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgSpanErrorMarkExclude, []string{"exception"})
	agent := newTestAgent(cfg)

	excluded := newSampledSpan(agent, "op", "/rpc")
	excluded.SetFailure(ErrorCategoryException)
	assert.Equal(t, int32(0), excluded.err.Load(),
		"an excluded category records nothing, not even ErrorCategoryUnknown")
	assert.Equal(t, int32(0), excluded.statusErr.Load(),
		"and the whole verdict is dropped, so the url stat is not failed either")

	// The categories that survived still record, and a SetFailure that names
	// none reports ErrorCategoryUnknown - always enabled.
	kept := newSampledSpan(agent, "op", "/rpc")
	kept.SetFailure(ErrorCategoryHttpStatus)
	kept.SetFailure()
	assert.Equal(t, int32(ErrorCategoryHttpStatus|ErrorCategoryUnknown), kept.err.Load(),
		"a transaction that failed for several reasons reports all of them")
}

// A nil carrier writes nothing on the sampled span, as on the noop tracer,
// instead of panicking only once the request is sampled.
func TestSpan_NilCarrier(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	tracer := agent.NewSpanTracer("root", "/rpc")
	defer tracer.EndSpan()

	assert.NotPanics(t, func() { tracer.Inject(nil) })
}

// The logging plugins call SetLogging from whichever goroutine logs with the
// request's tracer, so two of them at once must be a plain store, not a data
// race (run under -race).
func TestSpan_SetLogging_ConcurrentCallsAreRaceFree(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	tracer := agent.NewSpanTracer("root", "/rpc")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			tracer.Span().SetLogging(Logged)
		})
	}
	wg.Wait()
	tracer.EndSpan()

	assert.Equal(t, int32(Logged), tracer.(*span).loggingInfo.Load())
}

func TestSpanInject_ServiceNamePropagation(t *testing.T) {
	// v4 agent with a serviceName injects Pinpoint-pServiceName.
	span := defaultTestSpan()
	span.agent.serviceName = "MyService"
	span.NewSpanEvent("op")

	m := map[string]string{}
	span.Inject(&DistributedTracingContextMap{m})
	assert.Equal(t, "MyService", m[HeaderParentServiceName])
}

func TestSpanInject_NoServiceName_OmitsHeader(t *testing.T) {
	// v1/v3 agent (no serviceName) injects no Pinpoint-pServiceName header.
	span := defaultTestSpan()
	span.agent.serviceName = ""
	span.NewSpanEvent("op")

	m := map[string]string{}
	span.Inject(&DistributedTracingContextMap{m})
	_, ok := m[HeaderParentServiceName]
	assert.False(t, ok, "no serviceName -> no Pinpoint-pServiceName header")
}

func TestSpanExtract_ServiceName(t *testing.T) {
	span := defaultTestSpan()
	reader := &DistributedTracingContextMap{m: map[string]string{
		// Needs all three continue headers: without them this is a new
		// transaction and every other Pinpoint header is ignored on purpose.
		HeaderTraceId:           "t123456^12345^1",
		HeaderSpanId:            "67890",
		HeaderParentSpanId:      "123",
		HeaderParentServiceName: "UpstreamService",
	}}
	span.extractFrom(reader)
	assert.Equal(t, "UpstreamService", span.parentServiceName)
}

func TestSpanInjectExtract_ServiceNameRoundTrip(t *testing.T) {
	sender := defaultTestSpan()
	sender.agent.serviceName = "ServiceA"
	sender.txId = sender.agent.generateTransactionId()
	sender.NewSpanEvent("op")

	carrier := map[string]string{}
	sender.Inject(&DistributedTracingContextMap{carrier})

	receiver := defaultTestSpan()
	receiver.extractFrom(&DistributedTracingContextMap{carrier})
	assert.Equal(t, "ServiceA", receiver.parentServiceName)
}

// ClusterNamespace keeps clusters that call each other over one network
// apart, as Java's DefaultNameSpaceChecker does: a continued trace is joined
// unless this agent has a namespace and the peer sent a different one. A peer
// that sent none is accepted so that agents predating the header still link
// up; an empty value is a different namespace, not a missing header.
func Test_span_Extract_clusterNamespace(t *testing.T) {
	const upstream = "t123456^12345^1"
	tests := []struct {
		name      string
		mine      string
		headers   map[string]string
		continued bool
	}{
		{"no namespace configured accepts any peer", "", map[string]string{HeaderParentApplicationNamespace: "other"}, true},
		{"same namespace", "ns", map[string]string{HeaderParentApplicationNamespace: "ns"}, true},
		{"peer sent no namespace", "ns", map[string]string{}, true},
		{"different namespace", "ns", map[string]string{HeaderParentApplicationNamespace: "other"}, false},
		{"empty namespace is a different one", "ns", map[string]string{HeaderParentApplicationNamespace: ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			span := defaultTestSpan()
			span.agent.clusterNamespace = tt.mine
			m := map[string]string{
				HeaderTraceId:               upstream,
				HeaderSpanId:                "67890",
				HeaderParentSpanId:          "123",
				HeaderParentApplicationName: "upstream",
			}
			for k, v := range tt.headers {
				m[k] = v
			}

			span.extractFrom(&DistributedTracingContextMap{m})

			if tt.continued {
				assert.Equal(t, upstream, span.txId.String(), "continues the upstream transaction")
				assert.Equal(t, int64(67890), span.spanId, "spanId")
				assert.Equal(t, int64(123), span.parentSpanId, "parentSpanId")
				assert.Equal(t, "upstream", span.parentAppName, "parentAppName")
			} else {
				assert.Equal(t, span.agent.agentID, span.txId.AgentId, "starts a new local transaction")
				assert.Equal(t, int64(-1), span.parentSpanId, "root span")
				assert.NotEqual(t, int64(67890), span.spanId, "span id header must be ignored")
				assert.Empty(t, span.parentAppName, "parent app header must be ignored")
			}
		})
	}
}

// With ClusterNamespace set the agent names its cluster on every outbound
// call, as Java writes Pinpoint-pAppNamespace from profiler.cluster.namespace.
// Test_span_Inject covers the unset case, where the header is omitted.
func Test_span_Inject_clusterNamespace(t *testing.T) {
	span := defaultTestSpan()
	span.agent.clusterNamespace = "ns"
	span.NewSpanEvent("t")
	m := make(map[string]string)

	span.Inject(&DistributedTracingContextMap{m})

	assert.Equal(t, "ns", m[HeaderParentApplicationNamespace], HeaderParentApplicationNamespace)
}

// Inject renders the trace id, the span id and the application type once per
// span (and once per agent): a service fanning out to several callees paid
// those allocations per outbound call. What is left per Inject is the next
// span id, which is new every time.
func TestSpan_InjectRendersConstantHeadersOnce(t *testing.T) {
	a := newTestAgent(defaultConfig())
	s := newSampledSpan(a, "op", "/rpc")
	s.extractFrom(&DistributedTracingContextMap{m: map[string]string{}})
	s.NewSpanEvent("client")
	w := &DistributedTracingContextMap{m: map[string]string{}}
	s.Inject(w)
	tid := w.m[HeaderTraceId]

	assert.Equal(t, 1.0, testing.AllocsPerRun(100, func() { s.Inject(w) }), "one allocation, the next span id")
	assert.Equal(t, tid, w.m[HeaderTraceId], "the cached trace id is the span's")
	assert.Equal(t, strconv.FormatInt(s.spanId, 10), w.m[HeaderParentSpanId])
	assert.Equal(t, strconv.Itoa(int(a.appType)), w.m[HeaderParentApplicationType])
}

// len counts the open events; tests only.
func (s *stack) len() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return len(s.buf)
}
