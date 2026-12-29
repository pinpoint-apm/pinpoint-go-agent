package pinpoint

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	pb "github.com/pinpoint-apm/pinpoint-go-agent/v2/internal/protobuf"
	grpcmock "github.com/pinpoint-apm/pinpoint-go-agent/v2/internal/protobuf/mock"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	empty "google.golang.org/protobuf/types/known/emptypb"
)

type blockingAgentInfoClient struct {
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
}

func (c *blockingAgentInfoClient) RequestAgentInfo(ctx context.Context, _ *pb.PAgentInfo, _ ...grpc.CallOption) (*pb.PResult, error) {
	close(c.started)
	select {
	case <-ctx.Done():
		close(c.canceled)
		return nil, ctx.Err()
	case <-c.release:
		return nil, context.Canceled
	}
}

func (*blockingAgentInfoClient) PingSession(context.Context, ...grpc.CallOption) (pb.Agent_PingSessionClient, error) {
	return nil, nil
}

func Test_agentGrpc_registerAgentWithRetry_cancelsRequestOnShutdown(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.enable.Store(false)
	client := &blockingAgentInfoClient{
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
	}
	defer close(client.release)
	agent.agentGrpc = &agentGrpc{agentClient: client, agent: agent}

	agent.connectWg.Go(func() {
		agent.agentGrpc.registerAgentWithRetry()
	})

	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("RequestAgentInfo did not start")
	}

	shutdownDone := make(chan struct{})
	go func() {
		agent.Shutdown()
		close(shutdownDone)
	}()

	select {
	case <-client.canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not cancel RequestAgentInfo")
	}

	select {
	case <-shutdownDone:
	case <-time.After(time.Second):
		t.Fatal("Shutdown remained blocked after canceling RequestAgentInfo")
	}
}

func Test_spanGrpc_sendSpanBatch(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.spanGrpc = newMockSpanGrpc(agent)

	span := defaultSpan(agent)
	span.NewSpanEvent("t1")
	agent.spanGrpc.sendSpanBatchAsync([]*spanChunk{span.newEventChunk(true)})
	agent.spanGrpc.awaitInFlightSpanBatch()

	client := agent.spanGrpc.spanClient.(*mockSpanGrpcClient)
	assert.Equal(t, 1, client.requestCount(), "sendSpanBatch")
	assert.Len(t, client.lastRequest().GetSpan(), 1, "span batch size")
}

func Test_spanGrpc_sendSpanBatchEmptyReleasesPermit(t *testing.T) {
	spanGrpc := &spanGrpc{
		batchFlushTimeout:       time.Millisecond,
		concurrentRequestPermit: make(chan struct{}, 1),
	}

	spanGrpc.sendSpanBatchAsync(nil)
	// The message is built on the sender goroutine, so the release of a
	// permit taken for a batch that turns out empty is observable only once
	// that goroutine is done.
	spanGrpc.awaitInFlightSpanBatch()

	assert.Empty(t, spanGrpc.concurrentRequestPermit)
}

// Multi-producer enqueue with a draining consumer: the producer-contention
// path a loaded service exercises on every request.
func Benchmark_agent_enqueueSpan_parallel(b *testing.B) {
	agent := newTestAgent(defaultConfig())
	stop := startDrain(agent)
	defer stop()
	chunk := newTestSpanChunk(agent)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			agent.enqueueSpan(chunk)
		}
	})
}

// Every enqueue exercises the queue-full drop-oldest path: the queue is
// pre-filled and there is no consumer.
func Benchmark_agent_enqueueSpan_saturated(b *testing.B) {
	agent := newTestAgent(defaultConfig())
	agent.spanQueue = newSpanQueue(cacheSize)
	chunk := newTestSpanChunk(agent)
	for i := range agent.spanQueue.shards {
		shard := &agent.spanQueue.shards[i]
		for shard.tryEnqueue(chunk, &agent.spanQueue.closed) {
		}
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			agent.enqueueSpan(chunk)
		}
	})
}

func Test_spanGrpc_collectSpanBatch_stopsAtBatchSize(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	spanGrpc := newMockSpanGrpc(agent)
	spanGrpc.batchSize = 2
	spanGrpc.batchCollectDeadline = time.Second

	first := newTestSpanChunk(agent)
	second := newTestSpanChunk(agent)
	third := newTestSpanChunk(agent)
	queue := newSpanQueue(2)
	queue.enqueue(second)
	queue.enqueue(third)

	batch, closed := spanGrpc.collectSpanBatch(first, queue)

	assert.False(t, closed)
	assert.Equal(t, []*spanChunk{first, second}, batch)
	assert.Equal(t, 1, queue.length(), "third chunk should wait for the next batch")
}

// A chunk enqueued while the batch waits is picked up by the next poll, well
// before the collect deadline, though the wait no longer takes queue.wake.
func Test_spanGrpc_collectSpanBatch_pollsDuringTheWait(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	spanGrpc := newMockSpanGrpc(agent)
	spanGrpc.batchSize = 2
	spanGrpc.batchCollectDeadline = 10 * time.Second

	first := newTestSpanChunk(agent)
	second := newTestSpanChunk(agent)
	queue := newSpanQueue(2)
	time.AfterFunc(20*time.Millisecond, func() { queue.enqueue(second) })

	start := time.Now()
	batch, closed := spanGrpc.collectSpanBatch(first, queue)

	assert.False(t, closed)
	assert.Equal(t, []*spanChunk{first, second}, batch)
	assert.Less(t, time.Since(start), time.Second, "collected by a poll, not the deadline")
}

func Test_spanBatchPollInterval(t *testing.T) {
	assert.Equal(t, maxSpanBatchPollInterval, spanBatchPollInterval(500*time.Millisecond), "capped")
	assert.Equal(t, 2*time.Millisecond, spanBatchPollInterval(20*time.Millisecond), "a tenth of a short deadline")
	assert.Equal(t, maxSpanBatchPollInterval, spanBatchPollInterval(0), "a zero deadline cannot make a zero ticker")
}

func Test_spanGrpc_collectSpanBatch_flushesClosedQueue(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	spanGrpc := newMockSpanGrpc(agent)
	spanGrpc.batchSize = 50
	spanGrpc.batchCollectDeadline = time.Second

	first := newTestSpanChunk(agent)
	second := newTestSpanChunk(agent)
	queue := newSpanQueue(1)
	queue.enqueue(second)
	queue.close()

	batch, closed := spanGrpc.collectSpanBatch(first, queue)

	assert.True(t, closed)
	assert.Equal(t, []*spanChunk{first, second}, batch)
}

func Test_statStream_sendStat(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	statStream := committable(grpcmock.NewMockStat_SendAgentStatClient())
	statStream.OnSend(mock.Anything).Return(nil)
	client := grpcmock.NewMockStatClient()
	client.OnSendAgentStat(mock.Anything).Return(statStream, nil)
	agent.statGrpc = &statGrpc{statClient: client, agent: agent, maxSendMsgSize: agent.config.Int(CfgCollectorGrpcMaxSendMessageSize)}
	stream := agent.statGrpc.newStatStreamWithRetry()

	stats := make([]*pb.PAgentStat, 1)
	stats[0] = agent.stats.getStats()
	msg := makePAgentStatBatch(stats)
	err := stream.sendStats(msg)
	assert.NoError(t, err, "sendStats")
}

func newTestSpanChunk(agent *agent) *spanChunk {
	return defaultSpan(agent).newEventChunk(true)
}

func Test_statStream_sendStatRetry(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	statStream := committable(grpcmock.NewMockStat_SendAgentStatClient())
	statStream.OnSend(mock.Anything).Return(nil)
	client := grpcmock.NewMockStatClient()
	client.OnSendAgentStat(mock.Anything).Return((*grpcmock.MockStat_SendAgentStatClient)(nil), collectorDown()).Times(3)
	client.OnSendAgentStat(mock.Anything).Return(statStream, nil)
	agent.statGrpc = &statGrpc{statClient: client, agent: agent, maxSendMsgSize: agent.config.Int(CfgCollectorGrpcMaxSendMessageSize)}
	stream := agent.statGrpc.newStatStreamWithRetry()

	stats := make([]*pb.PAgentStat, 1)
	stats[0] = agent.stats.getStats()
	msg := makePAgentStatBatch(stats)
	err := stream.sendStats(msg)
	assert.NoError(t, err, "sendStats")
	client.AssertNumberOfCalls(t, "SendAgentStat", 4)
}

func Test_backOffUntilReady_abortsOnShutdown(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	// Port 1 has no listener, so this connection never becomes ready and the
	// back-off loop keeps waiting until it is told to stop.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	defer conn.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		backOffUntilReady(agent, conn, "test")
	}()

	// Let the goroutine reach the blocking wait. The first back-off interval is
	// at least 2.1s, so returning within 1s can only be the stop signal.
	time.Sleep(100 * time.Millisecond)
	agent.signalShutdown()

	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("backOffUntilReady did not return within 1s of shutdown")
	}
}

// A wait for readiness that shutdown cuts short ends the retries. With the
// phase stopping, workerContinues still holds while backOffUntilReady returns
// at once, and the loop between the two spun flat out - millions of failed
// opens, an error line each - until the phase reached stopped, a window that
// Config.Close can hold open for seconds.
func Test_newStreamWithRetry_stopsOnceShutdownCutsTheWait(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.config.offGrpc = false
	// An idle channel is not READY, so a failed open goes on to wait for it.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	agent.signalShutdown()
	require.Equal(t, phaseStopping, agent.enable.current())

	attempts := 0
	done := make(chan *pingStream, 1)
	go func() {
		done <- newStreamWithRetry(agent, conn, func() *pingStream { attempts++; return nil }, "test")
	}()
	select {
	case s := <-done:
		assert.False(t, s.open(), "no stream was opened")
	case <-time.After(time.Second):
		t.Fatal("newStreamWithRetry kept retrying while the agent was stopping")
	}
	assert.Equal(t, 1, attempts, "one open; the wait shutdown cut short ends the retries")
}

func Test_backOffSleep_rampsGentlyToCeiling(t *testing.T) {
	// 3s x 1.2^attempt, clamped at 30s, then randomized by +/-30%.
	wantMillis := []float64{
		3000, 3600, 4320, 5184, 6220.8, 7464.96, 8957.952, 10749.5424,
		12899.45088, 15479.341056, 18575.2092672, 22290.25112064,
		26748.301344768, 30000,
	}
	for attempt, want := range wantMillis {
		got := backOffSleep(attempt)
		lo := time.Duration(want * (1 - backOffJitter) * float64(time.Millisecond))
		hi := time.Duration(math.Ceil(want*(1+backOffJitter)) * float64(time.Millisecond))
		assert.GreaterOrEqual(t, got, lo, "attempt %d", attempt)
		assert.LessOrEqual(t, got, hi, "attempt %d", attempt)
	}

	// The ceiling holds once reached: 13 attempts of gentle ramp, unlike the
	// base-2 ramp this replaced, which pinned itself in 4.
	for attempt := len(wantMillis) - 1; attempt < 100; attempt++ {
		got := backOffSleep(attempt)
		assert.GreaterOrEqual(t, got, time.Duration(float64(backOffMaxInterval)*(1-backOffJitter)), "attempt %d", attempt)
		assert.LessOrEqual(t, got, time.Duration(float64(backOffMaxInterval)*(1+backOffJitter)), "attempt %d", attempt)
	}
}

func Test_waitUntilReady_connectsIdleChannel(t *testing.T) {
	// A NewClient channel starts IDLE, as every collector connection now does,
	// and stays there until told to connect: the state this path exists for.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	defer conn.Close()

	assert.Equal(t, connectivity.Idle, conn.GetState())
	assert.False(t, waitUntilReady(context.Background(), conn, 200*time.Millisecond, "test"))
	// waitUntilReady asks an IDLE channel to connect.
	assert.NotEqual(t, connectivity.Idle, conn.GetState())
}

// restartableServer is an empty gRPC server that can be stopped and brought
// back on the same address, to walk a channel through an outage and back.
type restartableServer struct {
	t    *testing.T
	addr string
	srv  *grpc.Server
}

func startRestartableServer(t *testing.T) *restartableServer {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &restartableServer{t: t, addr: lis.Addr().String()}
	s.serve(lis)
	return s
}

func (s *restartableServer) serve(lis net.Listener) {
	s.srv = grpc.NewServer()
	go s.srv.Serve(lis)
	s.t.Cleanup(s.srv.Stop)
}

func (s *restartableServer) stop() { s.srv.Stop() }

func (s *restartableServer) start() {
	s.t.Helper()
	lis, err := net.Listen("tcp", s.addr)
	require.NoError(s.t, err)
	s.serve(lis)
}

// dialRestartable is a READY channel to s, waited on under the given label.
func dialRestartable(t *testing.T, s *restartableServer, which string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(s.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.True(t, waitUntilReady(context.Background(), conn, 5*time.Second, which))
	return conn
}

// freshChannelStateLog starts the test from a channel label with no history:
// the record is package level on purpose (it must outlive the back-off
// attempts), so a repeated run would otherwise inherit the previous run's
// throttle window and counters.
func freshChannelStateLog(t *testing.T, which string) {
	reset := func() {
		channelStateLogsMu.Lock()
		delete(channelStateLogs, which)
		channelStateLogsMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// waitNotReady blocks until conn has noticed the server is gone.
func waitNotReady(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()
	require.Eventually(t, func() bool { return conn.GetState() != connectivity.Ready },
		5*time.Second, time.Millisecond, "channel never noticed the server stop")
}

// The moment the channel comes back is the one line the outage cannot be
// reconstructed without: it must be logged as a "-> READY" transition and
// closed with the outage summary, whether the wait found the channel in
// TRANSIENT_FAILURE or in CONNECTING.
func Test_waitUntilReady_logsRecoveryToReady(t *testing.T) {
	const which = "recovery-test"
	freshChannelStateLog(t, which)
	swapForTest(t, &dropReportInterval, time.Hour)
	var buf bytes.Buffer
	defer captureLogAt(&buf, logrus.InfoLevel)()

	srv := startRestartableServer(t)
	conn := dialRestartable(t, srv, which)

	srv.stop()
	waitNotReady(t, conn)
	// A wait that runs out against a dead collector drives the channel into
	// TRANSIENT_FAILURE and must say so at WARN: data is not being sent.
	buf.Reset()
	assert.False(t, waitUntilReady(context.Background(), conn, 300*time.Millisecond, which))
	assert.Contains(t, buf.String(), which+" connection not ready (state ")
	assert.Contains(t, buf.String(), "waited ")
	assert.Contains(t, buf.String(), "level=warning")

	srv.start()
	buf.Reset()
	require.True(t, waitUntilReady(context.Background(), conn, 5*time.Second, which))
	out := buf.String()
	assert.Contains(t, out, which+" connection state ", "the observed transitions are logged")
	assert.Contains(t, out, "-> READY", "the recovery transition is logged")
	assert.Contains(t, out, which+" connection ready again after ", "the outage is summarized on recovery")
	assert.Contains(t, out, "lifetime: not ready 1 times", "the loss counter is part of the summary")
	// The rotation count is process-wide, so other tests may have moved it.
	assert.Regexp(t, `waiting for READY in total, \d+ rotations`, out)
}

// A flapping channel must not turn the transition lines into a flood: inside
// one throttle window the lines collapse, but the first recovery to READY is
// always logged, since that is the line the outage is diagnosed from.
func Test_waitUntilReady_throttlesFlappingButKeepsFirstRecovery(t *testing.T) {
	const which = "flap-test"
	freshChannelStateLog(t, which)
	swapForTest(t, &dropReportInterval, time.Hour)
	var buf bytes.Buffer
	defer captureLogAt(&buf, logrus.InfoLevel)()

	srv := startRestartableServer(t)
	conn := dialRestartable(t, srv, which)
	buf.Reset()

	const flaps = 3
	for i := 0; i < flaps; i++ {
		srv.stop()
		waitNotReady(t, conn)
		srv.start()
		require.True(t, waitUntilReady(context.Background(), conn, 5*time.Second, which), "flap %d", i)
	}

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "-> READY"),
		"the first recovery is always logged, the later ones in the same window are held back")
	assert.Equal(t, 1, strings.Count(out, which+" connection ready again after "),
		"one outage summary per window")
	assert.Equal(t, flaps, strings.Count(out, "wait "+which+" connection ready"),
		"the entry line is untouched")
}

// backOffUntilReady calls waitUntilReady once per attempt for as long as the
// collector is down. The throttle lives outside the call, so the second and
// later attempts within a window add nothing to the log: one state line and
// one WARN, not one of each per attempt. The three direct calls below are what
// the back-off loop does per attempt, without its multi-second intervals.
func Test_waitUntilReady_throttlePersistsAcrossAttempts(t *testing.T) {
	const which = "attempts-test"
	freshChannelStateLog(t, which)
	swapForTest(t, &dropReportInterval, time.Hour)
	var buf bytes.Buffer
	defer captureLogAt(&buf, logrus.InfoLevel)()

	// Port 1 has no listener: every attempt goes IDLE -> CONNECTING ->
	// TRANSIENT_FAILURE and runs out.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	for attempt := 0; attempt < 3; attempt++ {
		assert.False(t, waitUntilReady(context.Background(), conn, 300*time.Millisecond, which), "attempt %d", attempt)
	}

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, which+" connection state "),
		"state lines from later attempts fall into the same throttle window")
	assert.Equal(t, 1, strings.Count(out, which+" connection not ready (state "),
		"the not-ready WARN is rate limited across attempts")
	assert.Equal(t, 3, strings.Count(out, "wait "+which+" connection ready"))
}

func Test_sendStreamWithTimeout_passesThroughResult(t *testing.T) {
	assert.NoError(t, sendStreamWithTimeout(func() error { return nil }, func() {}, time.Second, "test"))

	sendErr := status.Errorf(codes.Internal, "boom")
	assert.Equal(t, sendErr, sendStreamWithTimeout(func() error { return sendErr }, func() {}, time.Second, "test"))
}

func Test_sendStreamWithTimeout_waitsForStartedCallback(t *testing.T) {
	// Force Stop to lose to the timer while cancelStream is still running.
	// The helper must join that callback instead of letting cancellation escape.
	cancelStarted := make(chan struct{})
	finishCancel := make(chan struct{})
	cancelFinished := make(chan struct{})
	result := make(chan error, 1)
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishCancel) }) }
	defer finish()

	go func() {
		result <- sendStreamWithTimeout(
			func() error {
				<-cancelStarted
				return nil
			},
			func() {
				close(cancelStarted)
				<-finishCancel
				close(cancelFinished)
			},
			0, "test stream.Send()",
		)
	}()

	<-cancelStarted
	select {
	case err := <-result:
		t.Fatalf("returned %v while the cancellation callback was still running", err)
	case <-time.After(50 * time.Millisecond):
	}

	finish()
	select {
	case err := <-result:
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		select {
		case <-cancelFinished:
		default:
			t.Fatal("returned before the cancellation callback completed")
		}
	case <-time.After(time.Second):
		t.Fatal("did not return after the cancellation callback completed")
	}
}

// An unresponsive stream: Send blocks until the stream context is cancelled,
// which is how a grpc-go Send stuck on flow control behaves. The wrapper must
// unblock it via cancel and, running the send on the calling goroutine, leave
// no goroutines behind no matter how many sends time out.
func Test_sendStreamWithTimeout_unresponsiveStreamLeaksNothing(t *testing.T) {
	before := runtime.NumGoroutine()

	for i := 0; i < 100; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		err := sendStreamWithTimeout(
			func() error {
				<-ctx.Done()
				return ctx.Err()
			},
			cancel, time.Millisecond, "test stream.Send()",
		)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	}

	// Fired AfterFunc callbacks are joined before each call returns; give any
	// unrelated runtime cleanup a moment to settle before comparing.
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+2)
}

// failingMetaClient fails every metadata request with a fixed error, counting
// the attempts.
type failingMetaClient struct {
	calls int32
	err   error
	mu    sync.Mutex
	at    []time.Time
	// failFirst > 0 fails only the leading n calls and then succeeds; the zero
	// value fails every call.
	failFirst int32
}

// result mirrors a real client: an accepted request answers with
// PResult.Success=true, which the send path now requires.
func (c *failingMetaClient) result(context.Context, proto.Message) (*pb.PResult, error) {
	c.mu.Lock()
	c.at = append(c.at, time.Now())
	c.mu.Unlock()
	n := atomic.AddInt32(&c.calls, 1)
	if c.failFirst > 0 && n > c.failFirst {
		return &pb.PResult{Success: true}, nil
	}
	return nil, c.err
}

func (c *failingMetaClient) callCount() int32 {
	return atomic.LoadInt32(&c.calls)
}

func (c *failingMetaClient) callTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.at...)
}

func newFailingMetaAgentGrpc(agent *agent, err error) (*agentGrpc, *failingMetaClient) {
	failing := &failingMetaClient{err: err}
	return &agentGrpc{metaClient: metaClientFunc(failing.result), agent: agent}, failing
}

// One send is one attempt: the classifier hands a transport failure back to
// the retry schedule while budget remains and gives the item up at the bound.
func Test_metaVerdictOf_stopsAtRetryBound(t *testing.T) {
	down := status.Errorf(codes.Unavailable, "collector down")
	for attempts := 1; attempts < metaRetryMaxAttempts; attempts++ {
		assert.Equal(t, metaRetryLater, metaVerdictOf(down, attempts), "attempt %d has budget left", attempts)
	}
	assert.Equal(t, metaGiveUp, metaVerdictOf(down, metaRetryMaxAttempts))
	assert.Equal(t, metaDelivered, metaVerdictOf(nil, 1))
}

// A failing item is re-sent from the schedule, so the worker sends it exactly
// metaRetryMaxAttempts times and its cache entry is gone once the budget is.
func Test_sendMetaWorker_retriesUpToTheBound(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector down"))
	agent.agentGrpc = agentGrpc

	apiKey := apiCacheKey{"test.api", apiTypeInvocation}
	apiCached := func() bool { _, ok := agent.apiCache.peek(apiKey); return ok }
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	assert.Eventually(t, func() bool { return !apiCached() }, 5*time.Second, time.Millisecond,
		"the cache entry goes once the budget is spent")
	assert.Equal(t, int32(metaRetryMaxAttempts), failing.callCount(), "retryable errors must stop at the bound")

	agent.signalShutdown()
	agent.workerWg.Wait()
	assert.Equal(t, int32(metaRetryMaxAttempts), failing.callCount(), "no send past the bound")
}

// The first give-up since a delivery is released at once, so the next use
// re-registers the item as soon as the collector is over its failure. A run
// of give-ups - an outage - holds each cache entry for up to metaGiveUpParks
// retry delays: released at once, every hot key's next use minted a new id and
// ran through the attempt budget again every couple of seconds for as long as
// the collector was down. A delivery - the collector is back - releases it at
// the next delay.
func Test_sendMetaWorker_parksRepeatedGiveUpReleases(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector down"))
	agentGrpc.retryDelay = 50 * time.Millisecond
	agent.agentGrpc = agentGrpc

	apiKey := apiCacheKey{"test.api", apiTypeInvocation}
	apiCached := func() bool { _, ok := agent.apiCache.peek(apiKey); return ok }
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)
	defer func() {
		agent.signalShutdown()
		agent.workerWg.Wait()
	}()

	// Two delays for the attempts, well short of a park: only an immediate
	// release gets there in time.
	assert.Eventually(t, func() bool { return !apiCached() }, 10*agentGrpc.retryDelay, time.Millisecond,
		"the first give-up since a delivery must be released at once")

	// Re-registered, it gives up again with nothing delivered in between.
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))
	assert.Eventually(t, func() bool { return failing.callCount() == 2*metaRetryMaxAttempts },
		5*time.Second, time.Millisecond)
	assert.Never(t, func() bool { return !apiCached() }, 10*agentGrpc.retryDelay, time.Millisecond,
		"a repeated give-up was released at once")
	assert.Equal(t, int32(2*metaRetryMaxAttempts), failing.callCount(), "sent again while parked")

	// Well inside the parks left (20 delays): only the delivery can release it.
	agent.metaDelivered.Add(1) // another item got through: the collector is back
	assert.Eventually(t, func() bool { return !apiCached() }, 5*agentGrpc.retryDelay, time.Millisecond,
		"a delivery must end the park")
}

// Every metadata send fails while the collector is down, and an error line
// per failed send buried the host's log: the send sites log once an interval
// and say how many they held back.
func Test_sendMetadata_failureLogIsThrottled(t *testing.T) {
	metaSendLog = logThrottle{src: "grpc"}
	var buf bytes.Buffer
	defer captureWarnLog(&buf)()

	agentGrpc, _ := newFailingMetaAgentGrpc(newTestAgent(defaultConfig()), status.Errorf(codes.Unavailable, "collector down"))
	for i := 0; i < 100; i++ {
		assert.Error(t, agentGrpc.sendMetadata(stringMeta{id: 1, funcName: "test.error"}))
	}
	assert.Equal(t, 1, strings.Count(buf.String(), "send string metadata"), "logged per failed send")

	metaSendLog.next.Store(0) // the interval elapses
	assert.Error(t, agentGrpc.sendMetadata(stringMeta{id: 1, funcName: "test.error"}))
	assert.Contains(t, buf.String(), "(99 similar line(s) suppressed)")
}

// A collector that is up but refusing (Unavailable) answers at once, so the
// retry delay is the only thing spacing the attempts out: they must not fire
// back to back against an already overloaded collector.
func Test_sendMetaWorker_pausesBetweenAttempts(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector overloaded"))
	agentGrpc.retryDelay = 100 * time.Millisecond
	agent.agentGrpc = agentGrpc
	agent.metaChan <- apiMeta{id: 1, descriptor: "test.api", apiType: apiTypeInvocation}

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)
	assert.Eventually(t, func() bool { return failing.callCount() == metaRetryMaxAttempts },
		5*time.Second, time.Millisecond)
	agent.signalShutdown()
	agent.workerWg.Wait()

	at := failing.callTimes()
	require.Len(t, at, metaRetryMaxAttempts)
	for i := 1; i < len(at); i++ {
		assert.GreaterOrEqual(t, at[i].Sub(at[i-1]), agentGrpc.retryDelay, "attempt %d fired without the pause", i+1)
	}
}

// The retry wait lives in the schedule, not in a goroutine: while an item
// waits out its delay no permit is held, and shutdown does not sit the delay
// out either.
func Test_sendMetaWorker_retryWaitHoldsNoPermitAndStopsPromptly(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector overloaded"))
	agentGrpc.retryDelay = time.Hour
	agent.agentGrpc = agentGrpc

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	// More items than permits: every one is sent once and parked. With the
	// wait inside the send, the permits would be gone after the last one.
	items := 3 * agent.metaMaxConcurrentRequests()
	for i := 0; i < items; i++ {
		agent.metaChan <- stringMeta{id: int32(i), funcName: "f"}
	}
	assert.Eventually(t, func() bool { return int(failing.callCount()) == items }, 5*time.Second, time.Millisecond,
		"every item is attempted once while the earlier ones wait out their retry")
	assert.Eventually(t, func() bool { return agent.metaRetry.length() == items }, time.Second, time.Millisecond)

	agent.signalShutdown()
	assert.True(t, waitTimeout(&agent.workerWg, time.Second), "the worker must not wait out the retry delay")
	assert.Equal(t, int32(items), failing.callCount(), "no further attempt after shutdown")
}

func Test_metaVerdictOf_noRetryOnNonRetryableError(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Internal, "bad request"))

	err := agentGrpc.sendMetadata(stringMeta{id: 1, funcName: "test.error"})

	assert.Error(t, err)
	assert.Equal(t, metaRejected, metaVerdictOf(err, 1), "non-retryable errors must not retry")
	assert.Equal(t, int32(1), failing.callCount())
}

// A collector that keeps failing must not wedge the metadata worker: each item
// gives up at the retry bound, the worker moves on to the next item, and the
// failed items' cache entries are released so their next use re-registers them.
func Test_sendMetaWorker_movesOnAndReleasesCache(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector down"))
	agent.agentGrpc = agentGrpc

	apiKey := apiCacheKey{"test.api", apiTypeInvocation}
	apiCached := func() bool { _, ok := agent.apiCache.peek(apiKey); return ok }
	errCached := func() bool { _, ok := agent.errorCache.peek("test.error"); return ok }
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))
	assert.NotZero(t, agent.cacheError("test.error"))
	assert.True(t, apiCached())
	assert.True(t, errCached())

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	// both queued items exhaust their retry budget: the worker was not wedged
	// by the first one
	assert.Eventually(t, func() bool {
		return failing.callCount() == int32(2*metaRetryMaxAttempts)
	}, 5*time.Second, 5*time.Millisecond, "worker must drain both items, got %d calls", failing.callCount())

	// the failed items release their cache entries once their parks are
	// served, which a zero retry delay makes immediate...
	assert.Eventually(t, func() bool { return !apiCached() && !errCached() },
		5*time.Second, time.Millisecond, "the given-up items' cache entries were never released")

	agent.signalShutdown()
	agent.workerWg.Wait()

	// ...so the next use re-registers and re-enqueues the metadata. The
	// request path is refused while stopping, so the phase is put back to
	// running through the test seam for that check.
	agent.enable.Store(true)
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))
	assert.True(t, apiCached())
	assert.Equal(t, 1, len(agent.metaChan))
}

// blockingMetaClient parks every metadata request until release is closed,
// tracking how many requests are in flight at once.
type blockingMetaClient struct {
	mu      sync.Mutex
	current int
	max     int
	total   int
	release chan struct{}
}

func (c *blockingMetaClient) block(context.Context, proto.Message) (*pb.PResult, error) {
	c.mu.Lock()
	c.current++
	c.total++
	if c.current > c.max {
		c.max = c.current
	}
	c.mu.Unlock()

	<-c.release

	c.mu.Lock()
	c.current--
	c.mu.Unlock()
	return &pb.PResult{Success: true}, nil
}

func (c *blockingMetaClient) inFlight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *blockingMetaClient) stats() (max, total int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.max, c.total
}

// While earlier sends are still waiting on the collector, the worker must keep
// pulling items and pipeline up to metaMaxConcurrentRequests sends
// (Collector.Grpc.SpanBatchMaxConcurrentRequests) -- and no more.
func Test_sendMetaWorker_pipelinesUpToConcurrencyLimit(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	blocking := &blockingMetaClient{release: make(chan struct{})}
	agent.agentGrpc = &agentGrpc{metaClient: metaClientFunc(blocking.block), agent: agent}

	permits := agent.metaMaxConcurrentRequests()
	items := 2 * permits
	for i := 0; i < items; i++ {
		agent.metaChan <- apiMeta{id: int32(i), descriptor: "test.api", apiType: apiTypeInvocation}
	}

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	assert.Eventually(t, func() bool {
		return blocking.inFlight() == permits
	}, 5*time.Second, time.Millisecond, "sends must pipeline while the collector is slow")

	close(blocking.release)
	assert.Eventually(t, func() bool {
		_, total := blocking.stats()
		return total == items
	}, 5*time.Second, time.Millisecond, "every queued item must be sent")

	agent.signalShutdown()
	agent.workerWg.Wait()

	max, _ := blocking.stats()
	assert.Equal(t, permits, max, "in-flight sends must not exceed the limit")
}

func Test_config_agentInfoRefreshDefaults(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	assert.Equal(t, 24*60*60*1000, cfg.Int(CfgCollectorAgentInfoRefreshInterval))
	assert.Equal(t, defaultAgentInfoSendRetryInterval, cfg.Int(CfgCollectorAgentInfoSendRetryInterval))
	assert.Equal(t, defaultAgentInfoMaxTryPerAttempt, cfg.Int(CfgCollectorAgentInfoMaxTryPerAttempt))
}

// The refresh worker is gated on agentInfoRefreshInterval() > 0: it must run
// under the default config and stay off when the interval is explicitly 0.
func Test_agent_agentInfoRefreshInterval(t *testing.T) {
	tests := []struct {
		name string
		opts []ConfigOption
		want time.Duration
	}{
		{"default starts refresh", nil, 24 * time.Hour},
		{"zero disables refresh", []ConfigOption{WithCollectorAgentInfoRefreshInterval(0)}, 0},
		{"custom interval", []ConfigOption{WithCollectorAgentInfoRefreshInterval(20)}, 20 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, _ := NewConfig(append([]ConfigOption{WithAppName("TestApp")}, tt.opts...)...)
			assert.Equal(t, tt.want, newTestAgent(cfg).agentInfoRefreshInterval())
		})
	}
}

func Test_agentGrpc_refreshAgentInfo_stopsAtMaxTry(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	client := &mockAgentGrpcClient{failures: 1 << 30}
	agentGrpc := &agentGrpc{agentClient: client, agent: agent}

	ok := agentGrpc.refreshAgentInfo(3, time.Millisecond)

	assert.False(t, ok, "refresh must give up after maxTry sends")
	assert.Len(t, client.sentAgentInfo(), 3)
}

func Test_agentGrpc_refreshAgentInfo_stopsOnSuccess(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	client := &mockAgentGrpcClient{}
	agentGrpc := &agentGrpc{agentClient: client, agent: agent}

	ok := agentGrpc.refreshAgentInfo(3, time.Millisecond)

	assert.True(t, ok)
	assert.Len(t, client.sentAgentInfo(), 1)
}

// A refresh retry must carry a freshly built payload, not the snapshot the
// first attempt happened to capture: attempts are retryInterval apart, and this
// send is what corrects the collector's copy of a host name or IP that moved.
func Test_agentGrpc_refreshAgentInfo_rebuildsInfoPerAttempt(t *testing.T) {
	var n atomic.Int32
	swapForTest(t, &getHostName, func() string { return "host-" + strconv.Itoa(int(n.Add(1))) })

	cfg, _ := NewConfig(WithAppName("TestApp"))
	client := &mockAgentGrpcClient{failures: 1 << 30}
	agentGrpc := &agentGrpc{agentClient: client, agent: newTestAgent(cfg)}

	assert.False(t, agentGrpc.refreshAgentInfo(3, time.Millisecond))
	var hosts []string
	for _, info := range client.sentAgentInfo() {
		hosts = append(hosts, info.GetHostname())
	}
	assert.Equal(t, []string{"host-1", "host-2", "host-3"}, hosts,
		"every attempt must send the host name read at that attempt")
}

func Test_agent_refreshAgentInfoWorker_honorsInterval(t *testing.T) {
	cfg, _ := NewConfig(WithAppName("TestApp"),
		WithCollectorAgentInfoRefreshInterval(20),
		WithCollectorAgentInfoSendRetryInterval(10),
		WithCollectorAgentInfoMaxTryPerAttempt(1),
	)
	agent := newTestAgent(cfg)
	client := &mockAgentGrpcClient{}
	agent.agentGrpc = &agentGrpc{agentClient: client, agent: agent}

	agent.workerWg.Add(1)
	go agent.superviseWorker("agent info refresh", func() { agent.refreshAgentInfoWorker(20 * time.Millisecond) })

	require.Eventually(t, func() bool { return len(client.sentAgentInfo()) >= 2 }, 3*time.Second, 5*time.Millisecond, "worker must re-send agent info every interval")
	agent.signalShutdown()
	agent.workerWg.Wait()

	assert.GreaterOrEqual(t, len(client.sentAgentInfo()), 2, "worker must re-send agent info every interval")
}

// With no Collector.Grpc.* keys set, the channel options must come out at the
// documented defaults.
func Test_grpcChannelOptions_defaults(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"))
	assert.NoError(t, err)

	o := newGrpcChannelOptions(cfg)
	assert.Equal(t, 30*time.Second, o.keepAlive.Time, "keepalive time")
	assert.Equal(t, 60*time.Second, o.keepAlive.Timeout, "keepalive timeout")
	assert.Equal(t, false, o.keepAlive.PermitWithoutStream, "permit without calls")
	assert.Equal(t, int32(1*1024*1024), o.flowControlWindow, "flow control window")
	assert.Equal(t, 64*1024, o.writeBufferSize, "write buffer size")
	assert.Equal(t, 4*1024*1024, o.maxSendMsgSize, "max send message size")
	assert.Equal(t, 4*1024*1024, o.maxRecvMsgSize, "max receive message size")
	assert.Equal(t, uint32(8*1024), o.maxHeaderListSize, "max header list size")
	assert.Zero(t, o.idleTimeout, "idle timeout disabled: grpc-go would otherwise default to 30 minutes")
	assert.Len(t, o.dialOptions(insecure.NewCredentials()), 9)
}

func Test_grpcChannelOptions_configured(t *testing.T) {
	cfg, err := NewConfig(
		WithAppName("TestApp"),
		WithCollectorGrpcKeepAliveTime(10000),
		WithCollectorGrpcKeepAliveTimeout(20000),
		WithCollectorGrpcKeepAlivePermitWithoutCalls(true),
		WithCollectorGrpcMaxSendMessageSize(8*1024*1024),
		WithCollectorGrpcMaxReceiveMessageSize(16*1024*1024),
		WithCollectorGrpcFlowControlWindow(2*1024*1024),
		WithCollectorGrpcWriteBufferSize(512*1024),
		WithCollectorGrpcMaxHeaderListSize(16*1024),
		WithCollectorGrpcIdleTimeout(600000),
	)
	assert.NoError(t, err)

	o := newGrpcChannelOptions(cfg)
	assert.Equal(t, 10*time.Second, o.keepAlive.Time, "keepalive time")
	assert.Equal(t, 20*time.Second, o.keepAlive.Timeout, "keepalive timeout")
	assert.Equal(t, true, o.keepAlive.PermitWithoutStream, "permit without calls")
	assert.Equal(t, int32(2*1024*1024), o.flowControlWindow, "flow control window")
	assert.Equal(t, 512*1024, o.writeBufferSize, "write buffer size")
	assert.Equal(t, 8*1024*1024, o.maxSendMsgSize, "max send message size")
	assert.Equal(t, 16*1024*1024, o.maxRecvMsgSize, "max receive message size")
	assert.Equal(t, uint32(16*1024), o.maxHeaderListSize, "max header list size")
	assert.Equal(t, 10*time.Minute, o.idleTimeout, "idle timeout")
}

func Test_makePException_EmptyCallstack(t *testing.T) {
	e := &exception{
		err:         status.Error(codes.Unknown, "boom"),
		errorTime:   time.Now(),
		exceptionId: 1,
		className:   "status.Error",
	}

	var p *pb.PException
	assert.NotPanics(t, func() { p = makePException(e) })
	assert.Equal(t, "status.Error", p.ExceptionClassName)
	assert.Empty(t, p.StackTraceElement)
}

// One link of a cause chain can carry a whole SQL statement. The message is
// abbreviated the way the span's own error string is, so a deep chain of
// driver errors cannot grow the metadata message without bound.
func Test_makePException_AbbreviatesMessage(t *testing.T) {
	msg := strings.Repeat("e", 3*1024)
	p := makePException(&exception{
		err: errors.New(msg), errorTime: time.Now(),
	})
	assert.Equal(t, strings.Repeat("e", maxExceptionMessageSize)+"...(3072)", p.ExceptionMessage)
}

// The SetError name, the error text (a driver can echo binary data), the URL
// and a frame's build path are bytes the agent did not produce. Exception
// metadata that fails to marshal is lost: it is never retried.
func Test_makePExceptionMetaData_SanitizesInvalidUTF8(t *testing.T) {
	bad := "bad\xff"
	md := makePExceptionMetaData(&exceptionMeta{
		uriTemplate: "/" + bad,
		exceptions: []*exception{{
			className: bad,
			err:       errors.New(bad), errorTime: time.Now(),
		}},
	})
	md.Exceptions[0].StackTraceElement = makePStackTraceElementList([]frame{{file: "/home/caf\xe9/main.go"}})

	_, err := proto.Marshal(md)
	assert.NoError(t, err)
}

// --- metadata ---------------------------------------------------------------

// Each metadata type must reach the collector with the fields the caller
// supplied.
func Test_agentGrpc_sendMetadata_payloads(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, meta := newMockMetaAgentGrpc(agent)

	assert.NoError(t, agentGrpc.sendMetadata(apiMeta{id: 7, descriptor: "test.api", apiType: apiTypeInvocation}))
	assert.NoError(t, agentGrpc.sendMetadata(stringMeta{id: 8, funcName: "test.error"}))
	assert.NoError(t, agentGrpc.sendMetadata(sqlMeta{id: 9, sql: "SELECT 1"}))
	assert.NoError(t, agentGrpc.sendMetadata(sqlUidMeta{uid: []byte{0xde, 0xad}, sql: "SELECT 2"}))

	api, str, sql, sqlUid, _ := meta.sentMeta()

	require.Len(t, api, 1)
	assert.Equal(t, int32(7), api[0].GetApiId())
	assert.Equal(t, "test.api", api[0].GetApiInfo())
	assert.Equal(t, int32(-1), api[0].GetLine())
	assert.EqualValues(t, apiTypeInvocation, api[0].GetType())

	require.Len(t, str, 1)
	assert.Equal(t, int32(8), str[0].GetStringId())
	assert.Equal(t, "test.error", str[0].GetStringValue())

	require.Len(t, sql, 1)
	assert.Equal(t, int32(9), sql[0].GetSqlId())
	assert.Equal(t, "SELECT 1", sql[0].GetSql())

	require.Len(t, sqlUid, 1)
	assert.Equal(t, []byte{0xde, 0xad}, sqlUid[0].GetSqlUid())
	assert.Equal(t, "SELECT 2", sqlUid[0].GetSql())
}

// A statement can carry bytes that are not UTF-8 (a binary literal). A SQL UID
// item that fails to marshal is rejected and re-registered every retry delay.
func Test_agentGrpc_sendMetadata_SqlUidSanitizesInvalidUTF8(t *testing.T) {
	agentGrpc, meta := newMockMetaAgentGrpc(newTestAgent(defaultConfig()))

	require.NoError(t, agentGrpc.sendMetadata(sqlUidMeta{uid: []byte{1}, sql: "SELECT 'bad\xff'"}))

	_, _, _, sqlUid, _ := meta.sentMeta()
	require.Len(t, sqlUid, 1)
	_, err := proto.Marshal(sqlUid[0])
	assert.NoError(t, err)
}

// Exception metadata carries the transaction that raised it plus one entry per
// link of the recorded chain.
func Test_agentGrpc_sendExceptionMetadata(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, meta := newMockMetaAgentGrpc(agent)

	pcs := make([]uintptr, 8)
	pcs = pcs[:runtime.Callers(1, pcs)]
	errorTime := time.Unix(0, 1234*int64(time.Millisecond))

	assert.NoError(t, agentGrpc.sendMetadata(exceptionMeta{
		txId:        TransactionId{AgentId: "testAgent", StartTime: 11, Sequence: 22},
		spanId:      33,
		uriTemplate: "/test/uri",
		exceptions: []*exception{{
			exceptionId: 44,
			depth:       1,
			className:   "errors.errorString",
			err:         errors.New("boom"), errorTime: errorTime, pcs: pcs,
		}},
	}))

	_, _, _, _, except := meta.sentMeta()
	require.Len(t, except, 1)
	assert.Equal(t, "testAgent", except[0].GetTransactionId().GetAgentId())
	assert.Equal(t, int64(11), except[0].GetTransactionId().GetAgentStartTime())
	assert.Equal(t, int64(22), except[0].GetTransactionId().GetSequence())
	assert.Equal(t, int64(33), except[0].GetSpanId())
	assert.Equal(t, "/test/uri", except[0].GetUriTemplate())

	require.Len(t, except[0].GetExceptions(), 1)
	e := except[0].GetExceptions()[0]
	assert.Equal(t, int64(44), e.GetExceptionId())
	assert.Equal(t, "boom", e.GetExceptionMessage())
	assert.Equal(t, int32(1), e.GetExceptionDepth())
	assert.Equal(t, int64(1234), e.GetStartTime())
	assert.Equal(t, "errors.errorString", e.GetExceptionClassName())
	require.NotEmpty(t, e.GetStackTraceElement())
}

// The size guard follows the configured Collector.Grpc.MaxSendMessageSize,
// not the write buffer size: a message under the limit is sent, one over it is
// dropped before encoding, and configuring a lower limit lowers the guard.
func Test_agentGrpc_sendExceptionMetadata_sizeGuardFollowsConfiguredLimit(t *testing.T) {
	// A message that fits the 4MB send limit but exceeds the write buffer
	// must be sent; the two limits are unrelated.
	agent := newTestAgent(defaultConfig())
	agentGrpc, meta := newMockMetaAgentGrpc(agent)
	assert.NoError(t, agentGrpc.sendMetadata(exceptionMeta{uriTemplate: strings.Repeat("x", 2*grpcWriteBufferSize)}))
	_, _, _, _, except := meta.sentMeta()
	assert.Len(t, except, 1, "a message under MaxSendMessageSize is sent")

	// A lower limit in the config the connection is dialed with lowers the
	// guard.
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcMaxSendMessageSize(64*1024))
	require.NoError(t, err)
	agent = newTestAgent(cfg)
	agentGrpc, meta = newMockMetaAgentGrpc(agent)

	assert.NoError(t, agentGrpc.sendMetadata(exceptionMeta{uriTemplate: strings.Repeat("x", 32*1024)}))
	assert.Error(t, agentGrpc.sendMetadata(exceptionMeta{uriTemplate: strings.Repeat("x", 64*1024)}))
	_, _, _, _, except = meta.sentMeta()
	assert.Len(t, except, 1, "only the message under the configured limit reaches the collector")
}

// The guard keeps the limit the agent connection was dialed with: lowered at
// runtime, Collector.Grpc.MaxSendMessageSize, which is not dynamic, must not
// drop a message that connection still carries.
func Test_agentGrpc_sendExceptionMetadata_sizeGuardKeepsTheDialedLimit(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, err := newAgentGrpc(agent)
	require.NoError(t, err)
	defer agentGrpc.close()
	meta := &mockMetaGrpcClient{}
	agentGrpc.metaClient = metaClientFunc(meta.record)

	agent.config.Set(CfgCollectorGrpcMaxSendMessageSize, 64*1024)
	assert.NoError(t, agentGrpc.sendMetadata(exceptionMeta{uriTemplate: strings.Repeat("x", 128*1024)}))
	_, _, _, _, except := meta.sentMeta()
	assert.Len(t, except, 1, "the connection was dialed with the 4MB default")
}

// An oversized exception is reported as ResourceExhausted, which metaVerdictOf does
// not retry, so a message that can never fit is dropped after a single attempt.
func Test_agentGrpc_sendExceptionMetadata_oversizedIsSkippedWithoutRetry(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, meta := newMockMetaAgentGrpc(agent)
	oversized := &exceptionMeta{uriTemplate: strings.Repeat("x", grpcMaxMessageSize)}

	assert.Error(t, agentGrpc.sendMetadata(*oversized))
	_, _, _, _, except := meta.sentMeta()
	assert.Empty(t, except, "an oversized message must not reach the collector")

	err := agentGrpc.sendExceptionMetadata(makePExceptionMetaData(oversized))
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.False(t, isRetryableError(err), "an oversized message never becomes sendable by retrying")
}

// A retryable failure is retried within the attempt budget, and a send that
// then succeeds keeps its cache entry.
func Test_sendMetaWorker_succeedsAfterRetryableFailure(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	failing := &failingMetaClient{
		err:       status.Errorf(codes.Unavailable, "collector down"),
		failFirst: metaRetryMaxAttempts - 1,
	}
	agent.agentGrpc = &agentGrpc{metaClient: metaClientFunc(failing.result), agent: agent}

	apiKey := apiCacheKey{"test.api", apiTypeInvocation}
	apiCached := func() bool { _, ok := agent.apiCache.peek(apiKey); return ok }
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)
	assert.Eventually(t, func() bool { return failing.callCount() == metaRetryMaxAttempts },
		5*time.Second, time.Millisecond, "the last attempt in the budget succeeds")
	agent.signalShutdown()
	agent.workerWg.Wait()

	assert.True(t, apiCached(), "a send that succeeded on retry keeps its cache entry")
	assert.Equal(t, 0, agent.metaRetry.length())
}

func Test_isRetryableError(t *testing.T) {
	// Only a transport-level failure can succeed on a later attempt; anything
	// the collector rejected on its merits would be rejected again.
	assert.True(t, isRetryableError(status.Errorf(codes.Unavailable, "collector down")))
	assert.True(t, isRetryableError(status.Errorf(codes.DeadlineExceeded, "too slow")))
	assert.False(t, isRetryableError(status.Errorf(codes.Internal, "bad request")))
	assert.False(t, isRetryableError(status.Errorf(codes.ResourceExhausted, "too big")))
	assert.False(t, isRetryableError(errors.New("not a status")))
	assert.False(t, isRetryableError(nil))
}

// The sql and sql-uid caches are released the same way the api and string
// caches are when their metadata never reaches the collector, so the next use
// re-registers them.
func Test_sendMetaWorker_releasesSqlCachesOnFailure(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, failing := newFailingMetaAgentGrpc(agent, status.Errorf(codes.Unavailable, "collector down"))
	agent.agentGrpc = agentGrpc

	const sql = "SELECT * FROM t WHERE id = 1"
	sqlCached := func() bool { _, ok := agent.sqlCache.peek(sqlHashOf(sql)); return ok }
	sqlUidCached := func() bool { _, ok := agent.sqlUidCache.peek(sqlHashOf(sql)); return ok }
	assert.NotZero(t, agent.cacheSql(normalizedOf(sql), sql))
	assert.NotEmpty(t, agent.cacheSqlUid(normalizedOf(sql), sql))
	assert.True(t, sqlCached())
	assert.True(t, sqlUidCached())

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	assert.Eventually(t, func() bool {
		return failing.callCount() == int32(2*metaRetryMaxAttempts)
	}, 5*time.Second, 5*time.Millisecond, "worker must drain both items, got %d calls", failing.callCount())

	agent.signalShutdown()
	agent.workerWg.Wait()

	assert.False(t, sqlCached(), "a failed sql metadata send must release its cache entry")
	assert.False(t, sqlUidCached(), "a failed sql uid metadata send must release its cache entry")
}

// Every metadata type the agent can queue is dispatched by the worker to its
// own send call.
func Test_sendMetaWorker_sendsEveryMetadataType(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc, meta := newMockMetaAgentGrpc(agent)
	agent.agentGrpc = agentGrpc

	agent.metaChan <- apiMeta{id: 1, descriptor: "test.api", apiType: apiTypeInvocation}
	agent.metaChan <- stringMeta{id: 2, funcName: "test.error"}
	agent.metaChan <- sqlMeta{id: 3, sql: "SELECT 1"}
	agent.metaChan <- sqlUidMeta{uid: []byte{1, 2}, sql: "SELECT 2"}
	agent.metaChan <- exceptionMeta{
		spanId:     4,
		exceptions: []*exception{{exceptionId: 5, err: errors.New("boom")}},
	}

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	assert.Eventually(t, func() bool {
		api, str, sql, sqlUid, except := meta.sentMeta()
		return len(api) == 1 && len(str) == 1 && len(sql) == 1 && len(sqlUid) == 1 && len(except) == 1
	}, 5*time.Second, 5*time.Millisecond, "every queued metadata type must be sent")

	agent.signalShutdown()
	agent.workerWg.Wait()
}

// --- agent info -------------------------------------------------------------

// The registration payload describes the running process, and its headers ride
// along on the same context.
func Test_agentGrpc_makeAgentInfo(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc := newMockAgentGrpc(agent)

	ctx, info := agentGrpc.makeAgentInfo()

	assert.NotEmpty(t, info.GetHostname())
	assert.EqualValues(t, os.Getpid(), info.GetPid())
	assert.Equal(t, Version, info.GetAgentVersion())
	assert.Equal(t, runtime.Version(), info.GetVmVersion())
	assert.Equal(t, agent.appType, info.GetServiceType())
	assert.Equal(t, agent.config.Bool(CfgIsContainerEnv), info.GetContainer())

	meta := info.GetServerMetaData()
	assert.Equal(t, "Go Application", meta.GetServerInfo())
	require.Len(t, meta.GetServiceInfo(), 1)
	assert.Contains(t, meta.GetServiceInfo()[0].GetServiceName(), runtime.GOOS)
	assert.Contains(t, meta.GetServiceInfo()[0].GetServiceName(), runtime.GOARCH)

	assert.Equal(t, pb.PJvmGcType_JVM_GC_TYPE_UNKNOWN, info.GetJvmInfo().GetGcType())
	assert.Contains(t, info.GetJvmInfo().GetVmVersion(), runtime.Version())

	md, ok := metadata.FromOutgoingContext(ctx)
	require.True(t, ok, "agent info must carry the agent headers")
	assert.Equal(t, []string{agent.appName}, md.Get(headerAppName))
	assert.Equal(t, []string{agent.agentID}, md.Get(headerAgentID))
}

// vmArg is raw argv - bytes the process was started with, not something the
// agent produced - so it can hold anything the shell allows. A PAgentInfo with
// invalid UTF-8 fails to marshal, which fails registration permanently (every
// retry builds the same bytes), and an agent that never registers stores no
// traces.
func Test_agentGrpc_makeAgentInfo_SanitizesInvalidUTF8(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc := newMockAgentGrpc(agent)

	swapForTest(t, &os.Args, []string{"app", "--name=caf\xe9", "\x80", "--path=/tmp/\xff"})

	_, info := agentGrpc.makeAgentInfo()

	for _, arg := range info.GetServerMetaData().GetVmArg() {
		assert.True(t, utf8.ValidString(arg), "vmArg must be valid UTF-8: %q", arg)
	}
	_, err := proto.Marshal(info)
	require.NoError(t, err, "registration message must marshal")
}

// Collector.AgentInfo.SendArgs off keeps argv out of the registration: a
// command line can carry a password or a token.
func Test_agentGrpc_makeAgentInfo_SendArgsOff(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgCollectorAgentInfoSendArgs, false)
	agent := newTestAgent(cfg)
	agentGrpc := newMockAgentGrpc(agent)
	swapForTest(t, &os.Args, []string{"app", "--db-password=hunter2"})

	_, info := agentGrpc.makeAgentInfo()

	assert.Empty(t, info.GetServerMetaData().GetVmArg())
	assert.NotEmpty(t, info.GetServerMetaData().GetServiceInfo(), "the rest of the server metadata is still sent")
}

// The counterpart: sanitizing must not mangle legitimate non-ASCII argv.
func Test_agentGrpc_makeAgentInfo_KeepsValidUTF8(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agentGrpc := newMockAgentGrpc(agent)

	args := []string{"--name=\ud55c\uae00", "--emoji=\U0001f680", "--cjk=\u6f22\u5b57"}
	swapForTest(t, &os.Args, append([]string{"app"}, args...))

	_, info := agentGrpc.makeAgentInfo()

	assert.Equal(t, args, info.GetServerMetaData().GetVmArg())
	assert.True(t, utf8.ValidString(info.GetHostname()))
}

// WithServerInfo replaces the default; WithServiceInfo entries follow the
// agent's own Go build entry in call order instead of replacing it.
func Test_agentGrpc_makeAgentInfo_HostServerMetaData(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"),
		WithServerInfo("nginx/1.25"),
		WithServiceInfo("Connectors", "http-8080", "grpc-9090"),
		WithServiceInfo("Empty group"))
	require.NoError(t, err)
	agentGrpc := newMockAgentGrpc(newTestAgent(cfg))

	_, info := agentGrpc.makeAgentInfo()
	meta := info.GetServerMetaData()

	assert.Equal(t, "nginx/1.25", meta.GetServerInfo())
	require.Len(t, meta.GetServiceInfo(), 3)
	assert.Contains(t, meta.GetServiceInfo()[0].GetServiceName(), runtime.GOOS)
	assert.Equal(t, "Connectors", meta.GetServiceInfo()[1].GetServiceName())
	assert.Equal(t, []string{"http-8080", "grpc-9090"}, meta.GetServiceInfo()[1].GetServiceLib())
	assert.Equal(t, "Empty group", meta.GetServiceInfo()[2].GetServiceName())
	assert.Empty(t, meta.GetServiceInfo()[2].GetServiceLib())
}

// An empty ServerInfo is "not set", not an empty server description.
func Test_agentGrpc_makeAgentInfo_EmptyServerInfoKeepsDefault(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"), WithServerInfo(""))
	require.NoError(t, err)
	agentGrpc := newMockAgentGrpc(newTestAgent(cfg))

	_, info := agentGrpc.makeAgentInfo()

	assert.Equal(t, "Go Application", info.GetServerMetaData().GetServerInfo())
	assert.Len(t, info.GetServerMetaData().GetServiceInfo(), 1)
}

// Host-supplied metadata is sanitized like argv: one bad byte would fail the
// marshal of every registration attempt.
func Test_agentGrpc_makeAgentInfo_SanitizesHostServerMetaData(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"),
		WithServerInfo("caf\xe9"),
		WithServiceInfo("libs\x80", "a\xff", "ok"))
	require.NoError(t, err)
	agentGrpc := newMockAgentGrpc(newTestAgent(cfg))

	_, info := agentGrpc.makeAgentInfo()
	meta := info.GetServerMetaData()

	assert.True(t, utf8.ValidString(meta.GetServerInfo()), "serverInfo must be valid UTF-8: %q", meta.GetServerInfo())
	for _, si := range meta.GetServiceInfo() {
		assert.True(t, utf8.ValidString(si.GetServiceName()), "serviceName must be valid UTF-8: %q", si.GetServiceName())
		for _, lib := range si.GetServiceLib() {
			assert.True(t, utf8.ValidString(lib), "serviceLib must be valid UTF-8: %q", lib)
		}
	}
	assert.Equal(t, "ok", meta.GetServiceInfo()[1].GetServiceLib()[1])
	_, err = proto.Marshal(info)
	require.NoError(t, err, "registration message must marshal")
}

// --- local IP ---------------------------------------------------------------

// The local IP tests below run without network access: they only inspect
// local interfaces and the loopback route.

func Test_firstUnicastIP(t *testing.T) {
	ipNet := func(s string) net.Addr { return &net.IPNet{IP: net.ParseIP(s)} }

	assert.Equal(t, "", firstUnicastIP(nil))
	assert.Equal(t, "", firstUnicastIP([]net.Addr{ipNet("127.0.0.1"), ipNet("fe80::1"), ipNet("0.0.0.0")}),
		"loopback, link-local and unspecified addresses never identify a host")
	assert.Equal(t, "10.0.0.5", firstUnicastIP([]net.Addr{ipNet("fe80::1"), ipNet("2001:db8::1"), ipNet("10.0.0.5")}),
		"IPv4 wins over a routable IPv6 address listed before it")
	assert.Equal(t, "2001:db8::1", firstUnicastIP([]net.Addr{ipNet("fe80::1"), ipNet("2001:db8::1")}),
		"a routable IPv6 address is used when there is no IPv4")
	assert.Equal(t, "", firstUnicastIP([]net.Addr{&net.TCPAddr{IP: net.ParseIP("10.0.0.5")}}),
		"only interface (IPNet) addresses are considered")
}

func Test_firstInterfaceIP(t *testing.T) {
	// A host may legitimately have only a loopback interface, so the value is
	// only checked when there is one.
	if ip := firstInterfaceIP(); ip != "" {
		parsed := net.ParseIP(ip)
		require.NotNil(t, parsed, "must be a bare IP, not a CIDR")
		assert.False(t, parsed.IsLoopback())
		assert.False(t, parsed.IsLinkLocalUnicast())
	}
}

func Test_routeSourceIP(t *testing.T) {
	assert.Equal(t, "", routeSourceIP("127.0.0.1:9991"), "a loopback collector must not hide the host address")
	assert.Equal(t, "", routeSourceIP("not an address"))
}

// An IPv6 collector host must come back bracketed: unbracketed, neither the
// gRPC target nor localIP's SplitHostPort can tell the host from the port.
func Test_serverAddr_bracketsIPv6Host(t *testing.T) {
	for _, host := range []string{"collector.host", "10.0.0.1", "::1", "2001:db8::1"} {
		cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost(host), WithCollectorAgentPort(9991))
		require.NoError(t, err)

		addr := serverAddr(cfg, CfgCollectorAgentPort)
		gotHost, gotPort, err := net.SplitHostPort(addr)
		require.NoError(t, err, "addr %s", addr)
		assert.Equal(t, host, gotHost)
		assert.Equal(t, "9991", gotPort)
	}
}

func Test_localIP_neverLoopback(t *testing.T) {
	for _, collector := range []string{"localhost:9991", "127.0.0.1:9991", "[::1]:9991"} {
		if ip := localIP(collector); ip != "" {
			assert.False(t, net.ParseIP(ip).IsLoopback(), "collector %s", collector)
		}
	}
}

// A collector that answers Success=false (initializing, briefly refusing) is
// retried like a transport failure instead of leaving the agent permanently
// disabled.
func Test_agentGrpc_registerAgentWithRetry_retriesOnRejection(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockAgentGrpcClient{rejects: 2}
	agentGrpc := &agentGrpc{
		agentConn:          dialReadyConn(t),
		agentClient:        client,
		agent:              agent,
		registerRetryDelay: 10 * time.Millisecond,
	}

	assert.True(t, agentGrpc.registerAgentWithRetry())
	assert.Len(t, client.sentAgentInfo(), 3, "a rejected registration is retried until accepted")
}

// Shutdown ends the loop at once even while the collector keeps rejecting.
func Test_agentGrpc_registerAgentWithRetry_rejectionStopsOnShutdown(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.enable.Store(false)
	client := &mockAgentGrpcClient{rejects: 1 << 30}
	agentGrpc := &agentGrpc{
		agentConn:          dialReadyConn(t),
		agentClient:        client,
		agent:              agent,
		registerRetryDelay: time.Hour,
	}

	done := make(chan bool, 1)
	go func() { done <- agentGrpc.registerAgentWithRetry() }()
	require.Eventually(t, func() bool { return len(client.sentAgentInfo()) == 1 }, time.Second, time.Millisecond)
	agent.Shutdown()
	select {
	case ok := <-done:
		assert.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("registration kept retrying past shutdown")
	}
	assert.Len(t, client.sentAgentInfo(), 1)
}

// The boot retry is paced by Collector.AgentInfo.SendRetryInterval, not by the
// connection back-off, which an operator cannot tune and which escalates to 30s.
func Test_agentGrpc_registerAgentWithRetry_usesConfiguredRetryInterval(t *testing.T) {
	defer captureWarnLog(&bytes.Buffer{})()

	cfg := defaultConfig()
	cfg.Set(CfgCollectorAgentInfoSendRetryInterval, 120)
	client := &mockAgentGrpcClient{rejects: 2}
	agentGrpc := &agentGrpc{ // registerRetryDelay unset: this is the production pause
		agentConn:   dialReadyConn(t),
		agentClient: client,
		agent:       newTestAgent(cfg),
	}

	require.True(t, agentGrpc.registerAgentWithRetry())
	callAt := client.callTimes()
	require.Len(t, callAt, 3)
	for i := 1; i < len(callAt); i++ {
		gap := callAt[i].Sub(callAt[i-1])
		assert.GreaterOrEqual(t, gap, 84*time.Millisecond, "attempt %d fired inside the configured interval", i+1)
		assert.Less(t, gap, time.Second, "attempt %d waited the connection back-off, not the configured interval", i+1)
	}
}

// The AgentInfo is rebuilt on every attempt. An outage outlives the values in
// it - a NIC that comes up late, a hostname that moves, a reloaded option - and
// whatever the loop captured first is otherwise what the collector carries
// until the next refresh cycle.
func Test_agentGrpc_registerAgentWithRetry_rebuildsAgentInfoPerAttempt(t *testing.T) {
	defer captureWarnLog(&bytes.Buffer{})()

	cfg := defaultConfig()
	a := newTestAgent(cfg)
	a.enable.Store(false)
	client := &mockAgentGrpcClient{failures: 1 << 30}
	agentGrpc := &agentGrpc{
		agentConn:          dialReadyConn(t),
		agentClient:        client,
		agent:              a,
		registerRetryDelay: 20 * time.Millisecond,
	}

	go agentGrpc.registerAgentWithRetry()
	defer a.Shutdown()

	require.Eventually(t, func() bool { return len(client.sentAgentInfo()) > 0 }, time.Second, time.Millisecond)
	require.False(t, client.sentAgentInfo()[0].Container, "the first attempt reports the config as it was")

	cfg.Set(CfgIsContainerEnv, true)
	require.Eventually(t, func() bool {
		sent := client.sentAgentInfo()
		return len(sent) > 1 && sent[len(sent)-1].Container
	}, 2*time.Second, 5*time.Millisecond, "a change during the outage never reached the AgentInfo")
}

// The per-attempt failure lines say nothing about the consequence: until the
// collector accepts the AgentInfo there are no spans and no stats at all. The
// wait line is what connects the two, so it must appear while the retry runs,
// name which of the two failures it is, and stop the moment registration
// succeeds.
func Test_agentGrpc_registerAgentWithRetry_saysWhyTracingIsOff(t *testing.T) {
	swapForTest(t, &registrationWaitLogInterval, 10*time.Millisecond)

	var buf bytes.Buffer
	defer captureLogAt(&buf, logrus.InfoLevel)()

	register := func(client *mockAgentGrpcClient) bool {
		buf.Reset()
		agentGrpc := &agentGrpc{
			agentConn:          dialReadyConn(t),
			agentClient:        client,
			agent:              newTestAgent(defaultConfig()),
			registerRetryDelay: 20 * time.Millisecond,
		}
		return agentGrpc.registerAgentWithRetry()
	}

	require.True(t, register(&mockAgentGrpcClient{failures: 2}))
	out := buf.String()
	assert.Contains(t, out, "still waiting for agent registration")
	assert.Contains(t, out, "NewSpan is a noop and no stats are collected")
	assert.Contains(t, out, "collector unreachable or the send failed")
	assert.Less(t, strings.LastIndex(out, "still waiting for agent registration"),
		strings.Index(out, "agent registered"),
		"the wait line must stop once the collector accepts")

	require.True(t, register(&mockAgentGrpcClient{rejects: 2}))
	assert.Contains(t, buf.String(), "collector rejected the registration, likely permanent",
		"a collector that answered is a different story than one that never did")

	require.True(t, register(&mockAgentGrpcClient{}))
	assert.NotContains(t, buf.String(), "still waiting for agent registration",
		"a registration that succeeds at once must not log the wait")
}

// A connect that fails outside Shutdown must not leave the dead agent as the
// global: GetAgent falls back to Noop and NewAgent can be called again.
func Test_connectGrpcServer_failureReleasesGlobalAgent(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"), WithServiceName("test-service"), WithCollectorGrpcSslEnable(true), WithCollectorGrpcTrustCertFilePath("/nonexistent/ca.pem"))
	require.NoError(t, err)
	a, err := NewAgent(cfg)
	require.NoError(t, err)
	defer a.Shutdown()

	a.(*agent).connectWg.Wait()
	assert.False(t, a.Enable())
	assert.Equal(t, NoopAgent(), GetAgent(), "a dead agent must not stay global")
}

// Releasing the global makes Shutdown's identity-guarded Config.Close a no-op,
// and that Close is the only path that stops the config file watcher - so the
// release itself has to hand the watcher back, or every failed startup leaks a
// goroutine and an inotify watch for the life of the process.
func Test_connectGrpcServer_failureClosesConfigWatcher(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pinpoint-config.yaml")
	writeConfigRate(t, path, 1)

	cfg, err := NewConfig(WithAppName("TestApp"), WithServiceName("test-service"), WithConfigFile(path),
		WithCollectorGrpcSslEnable(true), WithCollectorGrpcTrustCertFilePath("/nonexistent/ca.pem"))
	require.NoError(t, err)
	// NewConfig starts the watcher, so the channel is captured before the
	// connect goroutine can close it - no race with the assertion below.
	done := requireWatcher(t, cfg)

	a, err := NewAgent(cfg)
	require.NoError(t, err)

	// Close waits for the watcher goroutine before connectWg is released, so
	// this needs no settling window.
	a.(*agent).connectWg.Wait()
	require.Equal(t, NoopAgent(), GetAgent(), "a dead agent must not stay global")
	requireWatcherDone(t, done)
	require.Nil(t, configWatcherDone(cfg), "watcher was not handed back by the release")

	// The user still owns the handle, and Shutdown - twice - must stay safe now
	// that the watcher is already gone.
	a.Shutdown()
	a.Shutdown()
	requireWatcherDone(t, done)
}

// closeGrpc runs from two places - the connect failure's release defer and
// Shutdown - and either may find a partly built set, or run second on the same
// connections.
func Test_agent_closeGrpc(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	require.NotPanics(t, agent.closeGrpc, "a connect that failed on the first dial leaves every field nil")

	conns := []*grpc.ClientConn{dialReadyConn(t), dialReadyConn(t), dialReadyConn(t), dialReadyConn(t)}
	agent.agentGrpc = &agentGrpc{agentConn: conns[0]}
	agent.spanGrpc = &spanGrpc{spanConn: conns[1]}
	agent.statGrpc = &statGrpc{statConn: conns[2]}
	agent.cmdGrpc = &cmdGrpc{cmdConn: conns[3]}

	agent.closeGrpc()
	agent.closeGrpc() // the release defer closes, then Shutdown closes again
	for i, conn := range conns {
		assert.Equal(t, connectivity.Shutdown, conn.GetState(), "connection %d was left open", i)
	}
}

// dialReadyConn returns a channel to an empty in-process gRPC server that is
// already READY, so the reconnect waits inside the retry loops return at once.
func dialReadyConn(t *testing.T) *grpc.ClientConn {
	t.Helper()

	conn, err := grpc.NewClient(startTestServer(t).Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.True(t, waitUntilReady(context.Background(), conn, 5*time.Second, "test"))
	return conn
}

// A transport failure is retried until the collector answers, with a
// registerRetryDelay pause between attempts.
func Test_agentGrpc_registerAgentWithRetry_retriesUntilSuccess(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockAgentGrpcClient{failures: 2}
	agentGrpc := &agentGrpc{
		agentConn:          dialReadyConn(t),
		agentClient:        client,
		agent:              agent,
		registerRetryDelay: 100 * time.Millisecond,
	}

	assert.True(t, agentGrpc.registerAgentWithRetry())
	assert.Len(t, client.sentAgentInfo(), 3, "registration retries until the collector accepts it")
	callAt := client.callTimes()
	for i := 1; i < len(callAt); i++ {
		assert.GreaterOrEqual(t, callAt[i].Sub(callAt[i-1]), agentGrpc.registerRetryDelay,
			"attempt %d fired without the pause", i+1)
	}
	assert.Equal(t, connectivity.Ready, agentGrpc.agentConn.GetState(),
		"the pause, not a reconnect, spaced the attempts")
}

// --- headers ----------------------------------------------------------------

// Every context the agent sends a collector RPC with is marked, so that gRPC
// client instrumentation applied to every connection in the process can skip
// the agent's own calls.
func TestIsInternalContext(t *testing.T) {
	ag := newTestAgent(defaultConfig())

	assert.False(t, IsInternalContext(context.Background()))
	assert.False(t, IsInternalContext(nil)) //lint:ignore SA1012 IsInternalContext tolerates nil on purpose
	assert.False(t, IsInternalContext(NewContext(context.Background(), NoopTracer())))

	assert.True(t, IsInternalContext(grpcMetadataContext(ag, -1)), "base outgoing context")
	assert.True(t, IsInternalContext(grpcMetadataContext(ag, 7)), "ping stream context")
	assert.True(t, IsInternalContext(commandMetadataContext(ag)), "command stream context")
	ctx, cancel := context.WithCancel(grpcMetadataContext(ag, -1))
	defer cancel()
	assert.True(t, IsInternalContext(ctx), "derived contexts keep the marker")
}

// Only the ping stream identifies a socket, and it must not pollute the header
// set every other RPC shares.
func Test_grpcMetadataContext_socketId(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	base := grpcMetadataContext(agent, -1)
	md, ok := metadata.FromOutgoingContext(base)
	require.True(t, ok)
	assert.Empty(t, md.Get(headerSocketID), "the shared header set carries no socket id")
	assert.Equal(t, []string{agent.appName}, md.Get(headerAppName))

	// Non-positive socket ids reuse the one context instead of rebuilding it.
	assert.Equal(t, base, grpcMetadataContext(agent, 0))

	pingMd, ok := metadata.FromOutgoingContext(grpcMetadataContext(agent, 7))
	require.True(t, ok)
	assert.Equal(t, []string{"7"}, pingMd.Get(headerSocketID))
	assert.Equal(t, []string{agent.appName}, pingMd.Get(headerAppName))

	md, _ = metadata.FromOutgoingContext(grpcMetadataContext(agent, -1))
	assert.Empty(t, md.Get(headerSocketID), "a ping's socket id must not leak into the shared set")
}

// --- span batch -------------------------------------------------------------

// newBoundedSpanGrpc returns a batch sender with a single permit and a short
// flush timeout, so permit contention resolves within a test's patience.
func newBoundedSpanGrpc(agent *agent, client *mockSpanGrpcClient) *spanGrpc {
	spanGrpc := newMockSpanGrpc(agent)
	spanGrpc.spanClient = client
	spanGrpc.batchSize = 1
	spanGrpc.batchFlushTimeout = 10 * time.Millisecond
	spanGrpc.batchCollectDeadline = 10 * time.Millisecond
	spanGrpc.concurrentRequestPermit = make(chan struct{}, 1)
	return spanGrpc
}

// A chunk's wire shape depends on what it is: only a finished synchronous span
// becomes a PSpan; non-final chunks and async spans stay PSpanChunks.
func Test_spanGrpc_sendSpanBatch_spanShapePerChunk(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.spanGrpc = newMockSpanGrpc(agent)

	final := defaultSpan(agent)
	final.NewSpanEvent("final")
	partial := defaultSpan(agent)
	partial.NewSpanEvent("partial")
	async := defaultSpan(agent)
	async.asyncId = 11
	async.asyncSequence = 3
	async.NewSpanEvent("async")

	agent.spanGrpc.sendSpanBatchAsync([]*spanChunk{
		final.newEventChunk(true), partial.newEventChunk(false), async.newEventChunk(true),
	})
	agent.spanGrpc.awaitInFlightSpanBatch()

	client := agent.spanGrpc.spanClient.(*mockSpanGrpcClient)
	batch := client.lastRequest().GetSpan()
	require.Len(t, batch, 3)
	assert.NotNil(t, batch[0].GetSpan(), "a final synchronous chunk is a PSpan")
	assert.NotNil(t, batch[1].GetSpanChunk(), "a non-final chunk is a PSpanChunk")
	assert.NotNil(t, batch[2].GetSpanChunk(), "an async span is a PSpanChunk even when final")
	assert.Equal(t, int32(11), batch[2].GetSpanChunk().GetLocalAsyncId().GetAsyncId())
	assert.Equal(t, int32(3), batch[2].GetSpanChunk().GetLocalAsyncId().GetSequence())
}

// encodingRecorder is a server stats.Handler that records the request
// encoding of every RPC, "" for an uncompressed one.
type encodingRecorder struct {
	mu        sync.Mutex
	encodings []string
}

func (r *encodingRecorder) HandleRPC(_ context.Context, rs stats.RPCStats) {
	if h, ok := rs.(*stats.InHeader); ok {
		r.mu.Lock()
		r.encodings = append(r.encodings, h.Compression)
		r.mu.Unlock()
	}
}

func (r *encodingRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.encodings)
}

func (r *encodingRecorder) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (r *encodingRecorder) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (r *encodingRecorder) HandleConn(context.Context, stats.ConnStats) {}

// startEncodingServer serves the services register adds on 127.0.0.1:0 until
// the test ends, and returns its port and the encodings it receives.
func startEncodingServer(t *testing.T, register func(*grpc.Server)) (int, *encodingRecorder) {
	t.Helper()
	rec := &encodingRecorder{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(grpc.StatsHandler(rec))
	register(srv)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().(*net.TCPAddr).Port, rec
}

// errNoGzip is how grpc-java answers a compression it cannot read.
var errNoGzip = status.Error(codes.Unimplemented, "Can't find decompressor for gzip")

// gzipRejectingSpanServer rejects its first SendSpanBatch with errNoGzip.
type gzipRejectingSpanServer struct {
	pb.UnimplementedSpanServer
	mu    sync.Mutex
	spans []int
}

func (s *gzipRejectingSpanServer) SendSpanBatch(_ context.Context, in *pb.PSpanMessageBatch) (*pb.PSpanResultBatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, len(in.GetSpan()))
	if len(s.spans) == 1 {
		return nil, errNoGzip
	}
	return &pb.PSpanResultBatch{}, nil
}

// Span batches go out gzip-compressed by default, and a collector that cannot
// read gzip turns compression off for the batches after the one it rejected.
func Test_spanGrpc_sendSpanBatch_gzipFallsBackToUncompressed(t *testing.T) {
	server := &gzipRejectingSpanServer{}
	port, rec := startEncodingServer(t, func(s *grpc.Server) { pb.RegisterSpanServer(s, server) })

	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost("127.0.0.1"), WithCollectorSpanPort(port))
	require.NoError(t, err)
	agent := newTestAgent(cfg)
	spanGrpc, err := newSpanGrpc(agent)
	require.NoError(t, err)
	defer spanGrpc.close()
	agent.spanGrpc = spanGrpc

	for range 2 {
		span := defaultSpan(agent)
		span.NewSpanEvent("t1")
		spanGrpc.sendSpanBatchAsync([]*spanChunk{span.newEventChunk(true)})
		spanGrpc.awaitInFlightSpanBatch()
	}

	// The span connection compresses with a compressor of its own, which a
	// call can only turn off by naming identity, gRPC's uncompressed encoding.
	assert.Equal(t, []string{"gzip", "identity"}, rec.seen())
	server.mu.Lock()
	defer server.mu.Unlock()
	assert.Equal(t, []int{1, 1}, server.spans, "the gzip batch decodes like the uncompressed one")
	assert.False(t, spanGrpc.compress.Load())
}

// gzipRejectingStatServer fails its first stream with errNoGzip at once, as
// grpc-java does from the request headers, and counts what later streams
// receive.
type gzipRejectingStatServer struct {
	pb.UnimplementedStatServer
	streams  atomic.Int32
	received atomic.Int32
}

func (s *gzipRejectingStatServer) SendAgentStat(stream pb.Stat_SendAgentStatServer) error {
	if s.streams.Add(1) == 1 {
		return errNoGzip
	}
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return stream.SendAndClose(&empty.Empty{})
			}
			return err
		}
		s.received.Add(1)
	}
}

// The stat stream is opened with gzip by default. A collector that cannot read
// it ends the stream, a later send sees only io.EOF, and the close behind it
// gets the status: the replacement stream is uncompressed.
func Test_statGrpc_gzipFallsBackToUncompressed(t *testing.T) {
	server := &gzipRejectingStatServer{}
	port, rec := startEncodingServer(t, func(s *grpc.Server) { pb.RegisterStatServer(s, server) })

	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost("127.0.0.1"), WithCollectorStatPort(port))
	require.NoError(t, err)
	agent := newTestAgent(cfg)
	statGrpc, err := newStatGrpc(agent)
	require.NoError(t, err)
	defer statGrpc.close()
	agent.statGrpc = statGrpc

	msg := makePAgentStatBatch([]*pb.PAgentStat{{Timestamp: time.Now().UnixMilli()}})
	stream := statGrpc.newStatStreamWithRetry()
	// The first sends can still succeed before the rejection reaches the
	// client; sendStatsOrReopen replaces the stream on the first that fails.
	require.Eventually(t, func() bool {
		stream = agent.sendStatsOrReopen(stream, msg)
		return server.received.Load() > 0
	}, 5*time.Second, 10*time.Millisecond)
	stream.close()

	// Like the span connection, the stat connection compresses with a
	// compressor of its own, which a stream turns off by naming identity.
	assert.Equal(t, []string{"gzip", "identity"}, rec.seen())
	assert.False(t, statGrpc.compress.Load())
}

// silentStatServer reads a stat stream to its end and sends nothing back
// before then, headers included, as the collector does: a client stream
// whose server stays silent is never committed by a receive.
type silentStatServer struct {
	pb.UnimplementedStatServer
	received atomic.Int32
}

func (s *silentStatServer) SendAgentStat(stream pb.Stat_SendAgentStatServer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			if errors.Is(err, io.EOF) {
				return stream.SendAndClose(&empty.Empty{})
			}
			return err
		}
		s.received.Add(1)
	}
}

// A sent stat must not outlive its send. An uncommitted grpc-go client
// stream keeps each sent message for a transparent retry until its gzipped
// payloads reach 256 KB, so the stat stream, which receives nothing until it
// closes, kept every stat of its life: some 5 MB over a 3 h soak.
func Test_statStream_doesNotKeepSentStats(t *testing.T) {
	server := &silentStatServer{}
	port, _ := startEncodingServer(t, func(s *grpc.Server) { pb.RegisterStatServer(s, server) })

	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost("127.0.0.1"), WithCollectorStatPort(port))
	require.NoError(t, err)
	agent := newTestAgent(cfg)
	statGrpc, err := newStatGrpc(agent)
	require.NoError(t, err)
	defer statGrpc.close()
	require.True(t, statGrpc.compress.Load(), "the stat stream is gzip by default, which hides the kept messages from the 256 KB cap")

	stream := statGrpc.newStatStreamWithRetry()
	require.True(t, stream.open())
	defer stream.close()

	const sends = 20
	var freed atomic.Int32
	for i := range sends {
		stats := make([]*pb.PAgentStat, 6)
		for j := range stats {
			stats[j] = &pb.PAgentStat{Timestamp: int64(i*10 + j), CollectInterval: 5000, Gc: &pb.PJvmGc{}}
		}
		msg := makePAgentStatBatch(stats)
		runtime.AddCleanup(msg, func(*atomic.Int32) { freed.Add(1) }, &freed)
		require.NoError(t, stream.sendStats(msg))
	}
	require.Eventually(t, func() bool { return server.received.Load() == sends }, 5*time.Second, 10*time.Millisecond)

	// The stream is still open, so whatever it kept is still reachable.
	assert.Eventually(t, func() bool {
		runtime.GC()
		return freed.Load() == sends
	}, 5*time.Second, 10*time.Millisecond, "the open stat stream kept sent stats alive")
	runtime.KeepAlive(stream)
}

// committingStream records the Context call that commits a grpc-go client
// stream.
type committingStream struct{ contexts *atomic.Int32 }

func (s *committingStream) Context() context.Context {
	s.contexts.Add(1)
	return context.Background()
}

// Every long-lived stream goes through newStreamHandle, so the commit there
// covers the command stream, which receives nothing until the collector's
// first command, as well as the stat stream.
func Test_newStreamHandle_commitsTheStream(t *testing.T) {
	var contexts atomic.Int32
	h := newStreamHandle[*committingStream](&committingStream{&contexts}, func() {}, streamAge{})
	assert.True(t, h.open())
	assert.Equal(t, int32(1), contexts.Load(), "the stream was handed out uncommitted")
}

// The caller that produced this trace is described on the accept event, service
// name included.
func Test_spanGrpc_sendSpanBatch_carriesParentInfo(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.spanGrpc = newMockSpanGrpc(agent)

	span := defaultSpan(agent)
	span.parentAppName = "ParentApp"
	span.parentAppType = 1500
	span.parentServiceName = "parent-service"
	span.acceptorHost = "acceptor:8080"
	span.rpcName = "/hello"
	span.endPoint = "endpoint:8080"
	span.remoteAddr = "10.0.0.1"
	span.NewSpanEvent("op")

	agent.spanGrpc.sendSpanBatchAsync([]*spanChunk{span.newEventChunk(true)})
	agent.spanGrpc.awaitInFlightSpanBatch()

	client := agent.spanGrpc.spanClient.(*mockSpanGrpcClient)
	batch := client.lastRequest().GetSpan()
	require.Len(t, batch, 1)
	accept := batch[0].GetSpan().GetAcceptEvent()
	assert.Equal(t, "/hello", accept.GetRpc())
	assert.Equal(t, "endpoint:8080", accept.GetEndPoint())
	assert.Equal(t, "10.0.0.1", accept.GetRemoteAddr())

	parent := accept.GetParentInfo()
	assert.Equal(t, "ParentApp", parent.GetParentApplicationName())
	assert.Equal(t, int32(1500), parent.GetParentApplicationType())
	assert.Equal(t, "parent-service", parent.GetParentServiceName())
	assert.Equal(t, "acceptor:8080", parent.GetAcceptorHost())
}

// A root span has no parent to describe, so it carries no PParentInfo.
func Test_spanGrpc_sendSpanBatch_rootSpanHasNoParentInfo(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.spanGrpc = newMockSpanGrpc(agent)

	span := defaultSpan(agent)
	span.rpcName = "/root"
	span.acceptorHost = "set-by-hand:8080"
	span.NewSpanEvent("op")

	agent.spanGrpc.sendSpanBatchAsync([]*spanChunk{span.newEventChunk(true)})
	agent.spanGrpc.awaitInFlightSpanBatch()

	client := agent.spanGrpc.spanClient.(*mockSpanGrpcClient)
	batch := client.lastRequest().GetSpan()
	require.Len(t, batch, 1)
	assert.Nil(t, batch[0].GetSpan().GetAcceptEvent().GetParentInfo())
}

// A chunk without a span carries nothing to report and must not reach the
// batch.
func Test_makePSpanMessageBatch_skipsEmptyChunks(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	builder := acquireSpanMessageBuilder()
	defer releaseSpanMessageBuilder(builder)

	batch := builder.makePSpanMessageBatch([]*spanChunk{nil, {span: nil}, newTestSpanChunk(agent)})

	assert.Len(t, batch.GetSpan(), 1)
}

// With every permit held by a slow collector, a new batch is dropped rather
// than parking the sender behind it; completing the in-flight request lets the
// next one through.
func Test_spanGrpc_sendSpanBatchAsync_permitExhaustionDropsBatch(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockSpanGrpcClient{hold: make(chan struct{})}
	spanGrpc := newBoundedSpanGrpc(agent, client)

	spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
	assert.Eventually(t, func() bool { return client.requestCount() == 1 },
		time.Second, time.Millisecond, "the first batch takes the only permit")

	spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
	assert.Equal(t, 1, client.requestCount(), "a batch that cannot get a permit is dropped, not queued")

	close(client.hold)
	spanGrpc.awaitInFlightSpanBatch()
	spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
	spanGrpc.awaitInFlightSpanBatch()
	assert.Equal(t, 2, client.requestCount(), "the released permit lets the next batch through")
	assert.Empty(t, spanGrpc.concurrentRequestPermit)
}

// A batch past Collector.Grpc.MaxSendMessageSize goes out in several requests
// rather than being refused whole, and a span chunk too large for any request
// is the only thing dropped.
func Test_spanGrpc_sendSpanBatchAsync_splitsAnOversizeBatch(t *testing.T) {
	var buf bytes.Buffer
	defer captureWarnLog(&buf)()

	// Four chunks of a little over 1 KB and a limit that takes two per
	// request; the fifth is over the limit on its own.
	const limit = 2500
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcMaxSendMessageSize(limit))
	require.NoError(t, err)
	agent := newTestAgent(cfg)
	client := &mockSpanGrpcClient{}
	spanGrpc := newMockSpanGrpc(agent)
	spanGrpc.spanClient = client

	chunk := func(size int) *spanChunk { return sizedSpanChunk(agent, size) }
	spanGrpc.sendSpanBatchAsync([]*spanChunk{chunk(1000), chunk(1000), chunk(1000), chunk(1000), chunk(3000)})
	spanGrpc.awaitInFlightSpanBatch()

	require.Equal(t, 2, client.requestCount(), "two spans fit a request")
	sent := 0
	for _, req := range client.requests {
		assert.LessOrEqual(t, proto.Size(req), limit, "every request stays within the limit")
		sent += len(req.GetSpan())
	}
	assert.Equal(t, 4, sent, "every span a request can carry is sent")
	assert.EqualValues(t, 1, agent.spanDrops.dropped.Load(), "the one span no request can carry is dropped")
	assert.Contains(t, buf.String(), "span dropped: ")
	assert.Contains(t, buf.String(), "exceeds "+CfgCollectorGrpcMaxSendMessageSize+" 2500")
	assert.Empty(t, spanGrpc.concurrentRequestPermit)
}

// Collector.Grpc.MaxSendMessageSize is not dynamic: grpc-go holds the span
// connection to the limit it was dialed with, so a value raised at runtime
// must not let a batch past that limit, which grpc-go would refuse with every
// span in it.
func Test_spanGrpc_sendSpanBatchAsync_splitsAtTheDialedLimit(t *testing.T) {
	const limit = 2500
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcMaxSendMessageSize(limit))
	require.NoError(t, err)
	agent := newTestAgent(cfg)
	spanGrpc, err := newSpanGrpc(agent)
	require.NoError(t, err)
	defer spanGrpc.close()
	client := &mockSpanGrpcClient{}
	spanGrpc.spanClient = client

	agent.config.Set(CfgCollectorGrpcMaxSendMessageSize, 4*limit)
	spanGrpc.sendSpanBatchAsync([]*spanChunk{sizedSpanChunk(agent, 1000), sizedSpanChunk(agent, 1000), sizedSpanChunk(agent, 1000)})
	spanGrpc.awaitInFlightSpanBatch()

	require.Equal(t, 2, client.requestCount(), "split at the dialed limit")
	for _, req := range client.requests {
		assert.LessOrEqual(t, proto.Size(req), limit)
	}
}

// sizedSpanChunk is a final span chunk whose one event carries size bytes of
// annotation.
func sizedSpanChunk(agent *agent, size int) *spanChunk {
	span := defaultSpan(agent)
	span.NewSpanEvent("event")
	span.SpanEvent().Annotations().AppendString(AnnotationArgs0, strings.Repeat("x", size))
	span.EndSpanEvent()
	return span.newEventChunk(true)
}

// splitSpanMessages keeps the order and the grouping exact: a batch is cut
// where the next message would not fit, and an oversize message is dropped
// without taking the messages around it with it.
func Test_splitSpanMessages(t *testing.T) {
	msg := func(size int) *pb.PSpanMessage {
		return &pb.PSpanMessage{Field: &pb.PSpanMessage_Span{Span: &pb.PSpan{
			TransactionId: &pb.PTransactionId{AgentId: "a", Sequence: int64(size)},
			AcceptEvent:   &pb.PAcceptEvent{Rpc: strings.Repeat("r", size)},
		}}}
	}
	framed := func(m *pb.PSpanMessage) int {
		return proto.Size(&pb.PSpanMessageBatch{Span: []*pb.PSpanMessage{m}})
	}
	small, big := msg(100), msg(1000)
	limit := framed(small)*2 + framed(small)/2 // two small ones, not three

	var drops dropReporter
	batches := splitSpanMessages([]*pb.PSpanMessage{small, small, small, big, small}, limit, &drops)

	require.Len(t, batches, 3)
	assert.Equal(t, []*pb.PSpanMessage{small, small}, batches[0])
	assert.Equal(t, []*pb.PSpanMessage{small}, batches[1], "the cut lands before the message that does not fit")
	assert.Equal(t, []*pb.PSpanMessage{small}, batches[2], "the oversize message is dropped, its neighbours kept")
	assert.EqualValues(t, 1, drops.dropped.Load())
	for _, b := range batches {
		assert.LessOrEqual(t, proto.Size(&pb.PSpanMessageBatch{Span: b}), limit)
	}
}

// A failed send returns its permit, so a collector outage cannot leak the
// sender's capacity away, and the spans it carried are counted as dropped.
func Test_spanGrpc_sendSpanBatchAsync_errorReleasesPermit(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockSpanGrpcClient{err: status.Errorf(codes.Unavailable, "collector down")}
	spanGrpc := newBoundedSpanGrpc(agent, client)

	for i := 0; i < 3; i++ {
		spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
		spanGrpc.awaitInFlightSpanBatch()
	}

	assert.Equal(t, 3, client.requestCount(), "a failed send must return its permit")
	assert.Empty(t, spanGrpc.concurrentRequestPermit)
	assert.EqualValues(t, 3, agent.spanDrops.dropped.Load(), "the spans a failed RPC lost are counted like every other span loss")
}

// A panic while building a batch message returns its permit.
func Test_spanGrpc_sendSpanBatchAsync_buildPanicReleasesPermit(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockSpanGrpcClient{}
	spanGrpc := newBoundedSpanGrpc(agent, client)

	// A nil event is dereferenced by makePSpanEvent, so the build panics
	// before any request reaches the collector.
	corrupt := newTestSpanChunk(agent)
	corrupt.eventChunk = []*spanEvent{nil}

	for i := 0; i < 3; i++ {
		spanGrpc.sendSpanBatchAsync([]*spanChunk{corrupt})
		spanGrpc.awaitInFlightSpanBatch()
	}
	require.Empty(t, spanGrpc.concurrentRequestPermit, "a panicking build returns its permit")
	assert.Zero(t, client.requestCount(), "no batch reached the collector")

	spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
	spanGrpc.awaitInFlightSpanBatch()
	assert.Equal(t, 1, client.requestCount(), "the sender still works after the panics")
}

// A partially rejected batch is a warning, not a sender failure: the permit
// comes back and later batches still go out.
func Test_spanGrpc_sendSpanBatchAsync_partialSuccessKeepsSending(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	client := &mockSpanGrpcClient{response: &pb.PSpanResultBatch{
		PartialSuccess: &pb.PPartialSuccess{RejectedSpans: 2, ErrorId: 7, ErrorMessage: "rejected"},
	}}
	spanGrpc := newBoundedSpanGrpc(agent, client)

	for i := 0; i < 2; i++ {
		spanGrpc.sendSpanBatchAsync([]*spanChunk{newTestSpanChunk(agent)})
		spanGrpc.awaitInFlightSpanBatch()
	}

	assert.Equal(t, 2, client.requestCount())
	assert.Empty(t, spanGrpc.concurrentRequestPermit)
}

func Test_handleSpanBatchResponse_toleratesEveryShape(t *testing.T) {
	assert.NotPanics(t, func() {
		handleSpanBatchResponse(nil)
		handleSpanBatchResponse(&pb.PSpanResultBatch{})
		handleSpanBatchResponse(&pb.PSpanResultBatch{PartialSuccess: &pb.PPartialSuccess{}})
		handleSpanBatchResponse(&pb.PSpanResultBatch{PartialSuccess: &pb.PPartialSuccess{ErrorMessage: "warning only"}})
		handleSpanBatchResponse(&pb.PSpanResultBatch{PartialSuccess: &pb.PPartialSuccess{RejectedSpans: 1}})
	})
}

// --- streams the collector never gave us ------------------------------------

// newXxxStreamWithRetry hands back an empty stream once the agent gives up, and
// every worker keeps calling into it until it notices. Sending must report
// Unavailable rather than dereferencing a nil stream.
func Test_streams_nilStreamReportsUnavailable(t *testing.T) {
	assert.Equal(t, codes.Unavailable, status.Code((&pingStream{}).sendPing()))
	assert.Equal(t, codes.Unavailable, status.Code((&statStream{}).sendStats(&pb.PStatMessage{})))
	assert.Equal(t, codes.Unavailable, status.Code((&cmdStream{}).sendFailMessage(1, "rejected")))
	assert.Equal(t, codes.Unavailable, status.Code((&activeThreadCountStream{}).sendActiveThreadCount()))

	_, err := (&cmdStream{}).recvCommandRequest()
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.False(t, (&pingStream{}).broken(), "a stream that was never opened did not break")

	assert.NotPanics(t, func() {
		(&pingStream{}).close()
		(&statStream{}).close()
		(&cmdStream{}).close()
		(&activeThreadCountStream{}).close()
	}, "closing a stream that was never opened is a no-op")
}

// --- commands ---------------------------------------------------------------

// The supportcommandcode header tells the collector which commands this agent
// serves; anything missing here is a command the web UI will never offer. The
// collector splits the value on ";" and both reference agents send the codes
// in ascending order.
func Test_supportCommandCodeHeader_format(t *testing.T) {
	served := []pb.PCommandType{
		pb.PCommandType_ECHO,
		pb.PCommandType_ACTIVE_THREAD_COUNT,
		pb.PCommandType_ACTIVE_THREAD_DUMP,
		pb.PCommandType_ACTIVE_THREAD_LIGHT_DUMP,
	}
	assert.True(t, slices.IsSorted(served), "codes must be advertised in ascending order")
	want := make([]string, len(served))
	for i, c := range served {
		want[i] = strconv.Itoa(int(c))
	}
	assert.Equal(t, strings.Join(want, ";"), supportCommandCodeHeader)
}

// The V2 command stream is registered from its headers alone, so the context
// handed to HandleCommandV2 must carry the agent headers plus the support code
// list -- and nothing else may carry it, since the collector's V1 handler drops
// a stream that does.
func Test_commandMetadataContext_carriesSupportCommandCode(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	md, ok := metadata.FromOutgoingContext(commandMetadataContext(agent))
	require.True(t, ok)
	assert.Equal(t, []string{"710;730;740;750"}, md.Get(headerSupportCommandCode))

	base, _ := metadata.FromOutgoingContext(grpcMetadataContext(agent, -1))
	assert.Empty(t, base.Get(headerSupportCommandCode), "only the command stream advertises support codes")
	for k, v := range base {
		assert.Equal(t, v, md.Get(k), "agent header %q", k)
	}
	assert.Len(t, md, len(base)+1)
}

// The stream itself is opened over HandleCommandV2 with that context; the
// deprecated HandleCommand is never called.
func Test_cmdGrpc_newHandleCommandStream_usesV2WithHeader(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	stream := committable(grpcmock.NewMockProfilerCommandService_HandleCommandV2Client())
	var got metadata.MD
	client := grpcmock.NewMockProfilerCommandServiceClient()
	client.OnHandleCommandV2(mock.Anything).Run(func(args mock.Arguments) {
		got, _ = metadata.FromOutgoingContext(args.Get(0).(context.Context))
	}).Return(stream, nil)
	agent.cmdGrpc = &cmdGrpc{cmdClient: client, agent: agent, atcStreams: atcStreams{agent: agent}}

	s := agent.cmdGrpc.newHandleCommandStream()
	require.NotNil(t, s)
	s.cancel()

	client.AssertNumberOfCalls(t, "HandleCommandV2", 1)
	client.AssertNotCalled(t, "HandleCommand", mock.Anything)
	assert.Equal(t, []string{"710;730;740;750"}, got.Get(headerSupportCommandCode))
}

// A stream refused because Shutdown closed the connection under the worker
// opening it is the shutdown working. The live suite caught it as an ERROR on
// an agent stopped 16 ms after it registered:
// "make command stream - rpc error: code = Canceled desc = grpc: the client
// connection is closing".
func Test_cmdGrpc_newHandleCommandStream_closedByShutdownIsNotAnError(t *testing.T) {
	open := func(t *testing.T, stop bool) string {
		agent := newTestAgent(defaultConfig())
		conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		agent.cmdGrpc = &cmdGrpc{cmdConn: conn, cmdClient: pb.NewProfilerCommandServiceClient(conn), agent: agent, atcStreams: atcStreams{agent: agent}}
		if stop {
			agent.signalShutdown()
		}
		require.NoError(t, conn.Close())

		cmdStreamOpenLog = logThrottle{src: "grpc"}
		var buf bytes.Buffer
		defer captureLogAt(&buf, logrus.InfoLevel)()
		assert.Nil(t, agent.cmdGrpc.newHandleCommandStream(), "a closed connection opens no stream")
		return buf.String()
	}

	t.Run("while stopping", func(t *testing.T) {
		out := open(t, true)
		assert.NotContains(t, out, "level=error")
		assert.Contains(t, out, "level=info")
		assert.Contains(t, out, "make command stream - agent is shutting down")
		assert.Contains(t, out, "the client connection is closing", "the cause is still in the line")
	})
	// The same refusal on an agent that is not shutting down is a fault.
	t.Run("while running", func(t *testing.T) {
		out := open(t, false)
		assert.Contains(t, out, "level=error")
		assert.Contains(t, out, "make command stream - ")
	})
}

// Only the shutdown's own refusal is demoted: a collector that is down while
// the agent stops still fails the stat worker's last send, and says so.
func Test_logStreamOpenFailure_levels(t *testing.T) {
	closing := status.Error(codes.Canceled, "grpc: the client connection is closing")
	down := status.Error(codes.Unavailable, "connection refused")
	for _, tt := range []struct {
		name  string
		stop  bool
		err   error
		level string
	}{
		{"running, connection closing", false, closing, "level=error"},
		{"running, collector down", false, down, "level=error"},
		{"stopping, connection closing", true, closing, "level=info"},
		{"stopping, collector down", true, down, "level=error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := newTestAgent(defaultConfig())
			if tt.stop {
				agent.signalShutdown()
			}
			site := logThrottle{src: "grpc"}
			var buf bytes.Buffer
			defer captureLogAt(&buf, logrus.InfoLevel)()

			logStreamOpenFailure(agent, &site, "stat", tt.err)
			logStreamOpenFailure(agent, &site, "stat", tt.err)

			out := buf.String()
			assert.Contains(t, out, tt.level)
			assert.Contains(t, out, "make stat stream - ")
			if tt.level == "level=info" {
				assert.NotContains(t, out, "level=error")
				assert.Equal(t, 2, strings.Count(out, "make stat stream"), "the shutdown line is not throttled")
				assert.Zero(t, site.suppressed.Load(), "and leaves the site's interval to a real failure")
			} else {
				assert.Equal(t, 1, strings.Count(out, "make stat stream"), "an error is throttled as before")
			}
		})
	}
}

func Test_cmdGrpc_sendEcho(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	_, client := newMockCmdGrpc(agent)

	agent.cmdGrpc.sendEcho(9, "hello")

	echoes := client.sentEchoes()
	require.Len(t, echoes, 1)
	assert.Equal(t, "hello", echoes[0].GetMessage())
	assert.Equal(t, int32(9), echoes[0].GetCommonResponse().GetResponseId())
	assert.Equal(t, int32(0), echoes[0].GetCommonResponse().GetStatus())
}

func Test_cmdGrpc_sendActiveThreadDump(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	_, client := newMockCmdGrpc(agent)

	dump := &goroutineDump{}
	for id := int64(1); id <= 2; id++ {
		dump.goroutines = append(dump.goroutines, testGoroutine(id))
	}

	agent.cmdGrpc.sendActiveThreadDump(1, 0, []string{"goroutine 2"}, dump)
	agent.cmdGrpc.sendActiveThreadLightDump(2, 0, dump)

	dumps, lightDumps := client.sentDumps()

	require.Len(t, dumps, 1)
	assert.Equal(t, int32(1), dumps[0].GetCommonResponse().GetResponseId())
	assert.Equal(t, int32(0), dumps[0].GetCommonResponse().GetStatus())
	assert.Equal(t, "Go", dumps[0].GetType())
	assert.Equal(t, runtime.Version(), dumps[0].GetVersion())
	require.Len(t, dumps[0].GetThreadDump(), 1, "only the requested goroutine is dumped")
	assert.Equal(t, "goroutine 2", dumps[0].GetThreadDump()[0].GetThreadDump().GetThreadName())

	require.Len(t, lightDumps, 1)
	assert.Equal(t, int32(2), lightDumps[0].GetCommonResponse().GetResponseId())
	assert.Equal(t, int32(0), lightDumps[0].GetCommonResponse().GetStatus())
	assert.Len(t, lightDumps[0].GetThreadDump(), 2, "a light dump reports every goroutine")
}

// A dump the runtime could not produce is reported as a failed response, not as
// an empty successful one.
func Test_cmdGrpc_sendActiveThreadDump_reportsDumpFailure(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	_, client := newMockCmdGrpc(agent)

	agent.cmdGrpc.sendActiveThreadDump(1, 0, nil, nil)
	agent.cmdGrpc.sendActiveThreadLightDump(2, 0, nil)

	dumps, lightDumps := client.sentDumps()
	const failMsg = "An error occurred while dumping Goroutine"

	require.Len(t, dumps, 1)
	assert.Equal(t, int32(-1), dumps[0].GetCommonResponse().GetStatus())
	assert.Equal(t, failMsg, dumps[0].GetCommonResponse().GetMessage().GetValue())
	assert.Empty(t, dumps[0].GetThreadDump())

	require.Len(t, lightDumps, 1)
	assert.Equal(t, int32(-1), lightDumps[0].GetCommonResponse().GetStatus())
	assert.Equal(t, failMsg, lightDumps[0].GetCommonResponse().GetMessage().GetValue())
	assert.Empty(t, lightDumps[0].GetThreadDump())
}

// The entry point is the request URL path, which percent-decoding can fill with
// any bytes, and the stack trace carries the build machine's source paths. One
// such string fails the whole dump reply while that request is in flight.
func Test_makePActiveThreadDump_SanitizesInvalidUTF8(t *testing.T) {
	g := testGoroutine(1)
	g.span.entryPoint = "bad\xff"
	g.addLine([]byte("\t/tmp/caf\xe9/app/main.go:1 +0x1"))

	_, err := proto.Marshal(makePActiveThreadDump(g))
	assert.NoError(t, err)
	_, err = proto.Marshal(makePActiveThreadLightDump(g))
	assert.NoError(t, err)
}

// dialOptions returns opaque grpc.DialOptions, so the flow-control settings
// can only be checked on the wire. A correctly configured client advertises the
// window as SETTINGS_INITIAL_WINDOW_SIZE (the per-stream window) and then
// raises the stream-0 window from the 64KB default to the same value with a
// WINDOW_UPDATE (the connection window). Without WithInitialConnWindowSize no
// WINDOW_UPDATE is sent and the connection stays capped at 64KB.
func Test_grpcChannelOptions_dialOptions_flowControlWindow(t *testing.T) {
	const window = 1 * 1024 * 1024
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcFlowControlWindow(window))
	require.NoError(t, err)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	opts := newGrpcChannelOptions(cfg).dialOptions(insecure.NewCredentials())
	cc, err := grpc.NewClient(collectorTarget(cfg, ln.Addr().String()), opts...)
	require.NoError(t, err)
	defer cc.Close()
	cc.Connect()

	conn, err := ln.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	preface := make([]byte, len(http2.ClientPreface))
	_, err = io.ReadFull(conn, preface)
	require.NoError(t, err)
	require.Equal(t, http2.ClientPreface, string(preface))

	fr := http2.NewFramer(io.Discard, conn)
	frame, err := fr.ReadFrame()
	require.NoError(t, err)
	settings, ok := frame.(*http2.SettingsFrame)
	require.True(t, ok, "first frame must be SETTINGS, got %T", frame)
	streamWindow, ok := settings.Value(http2.SettingInitialWindowSize)
	require.True(t, ok, "SETTINGS must carry INITIAL_WINDOW_SIZE")
	assert.Equal(t, uint32(window), streamWindow, "stream window")

	frame, err = fr.ReadFrame()
	require.NoError(t, err)
	update, ok := frame.(*http2.WindowUpdateFrame)
	require.True(t, ok, "connection WINDOW_UPDATE must follow SETTINGS, got %T", frame)
	assert.Equal(t, uint32(0), update.StreamID, "window update must target the connection")
	assert.Equal(t, uint32(window-65535), update.Increment, "connection window")
}

// Metadata sends carry metaGrpcTimeOut, so a hung collector cannot pin
// sendMetaWorker's permits past it while metaChan fills and refuses new items.
// The other 5s timeouts would pass a check against the production value, so
// the test sets one no other timeout has.
func Test_sendApiMetadata_usesMetaDeadline(t *testing.T) {
	swapForTest(t, &metaGrpcTimeOut, 42*time.Second)
	cfg, _ := NewConfig(WithAppName("TestApp"))
	agent := newTestAgent(cfg)
	var deadline time.Time
	client := metaClientFunc(func(ctx context.Context, _ proto.Message) (*pb.PResult, error) {
		deadline, _ = ctx.Deadline()
		return &pb.PResult{Success: true}, nil
	})
	agentGrpc := &agentGrpc{metaClient: client, agent: agent}

	before := time.Now()
	assert.NoError(t, agentGrpc.sendMetadata(apiMeta{id: 1}))
	assert.WithinDuration(t, before.Add(metaGrpcTimeOut), deadline, time.Second)
}

// Renewal is off unless configured: the defaults are zero, negative values
// normalize to zero, and no service config (the tenth dial option) is added,
// so the channel keeps grpc-go's default pick_first policy.
func Test_config_grpcRenewalDisabledByDefault(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"))
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.Int(CfgCollectorGrpcConnectionMaxAge))
	assert.Equal(t, 0, cfg.Int(CfgCollectorGrpcStreamMaxAge))
	assert.Zero(t, newGrpcChannelOptions(cfg).connectionMaxAge)
	assert.Len(t, newGrpcChannelOptions(cfg).dialOptions(insecure.NewCredentials()), 9)

	cfg, err = NewConfig(WithAppName("TestApp"),
		WithCollectorGrpcConnectionMaxAge(-1), WithCollectorGrpcStreamMaxAge(-1))
	require.NoError(t, err)
	assert.Equal(t, 0, cfg.Int(CfgCollectorGrpcConnectionMaxAge))
	assert.Equal(t, 0, cfg.Int(CfgCollectorGrpcStreamMaxAge))

	agent := newTestAgent(cfg)
	assert.False(t, newStreamAge(agent).expired())
	assert.True(t, newStreamAge(agent).expiresAt.IsZero(), "a disabled max age never expires a stream")
}

func Test_grpcChannelOptions_connectionMaxAgeSelectsExpiringPolicy(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcConnectionMaxAge(600000))
	require.NoError(t, err)

	o := newGrpcChannelOptions(cfg)
	assert.Equal(t, 10*time.Minute, o.connectionMaxAge)
	assert.Len(t, o.dialOptions(insecure.NewCredentials()), 10, "the default service config selecting the policy")
}

func Test_streamAge_expiresWithinJitter(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorGrpcStreamMaxAge(1000))
	require.NoError(t, err)
	agent := newTestAgent(cfg)

	before := time.Now()
	age := newStreamAge(agent)
	assert.False(t, age.expired())
	assert.WithinRange(t, age.expiresAt, before.Add(900*time.Millisecond), time.Now().Add(1100*time.Millisecond))

	assert.True(t, streamAge{expiresAt: before}.expired())
}

func Test_randomize_staysWithinJitter(t *testing.T) {
	for i := 0; i < 1000; i++ {
		got := randomize(time.Second, streamAgeJitter)
		assert.GreaterOrEqual(t, got, 900*time.Millisecond)
		assert.LessOrEqual(t, got, 1100*time.Millisecond)
	}
}

// --- collector rejection ----------------------------------------------------

// rejectingMetaClient answers every metadata request with PResult.Success=false,
// the way a collector refuses a payload it will not store, counting the calls.
func rejectingMetaClient(calls *atomic.Int32) metaClientFunc {
	return func(context.Context, proto.Message) (*pb.PResult, error) {
		calls.Add(1)
		return &pb.PResult{Success: false, Message: "unsupported metadata"}, nil
	}
}

// A rejection is a verdict on the payload, not a transport hiccup: the send
// fails, and it fails without burning the retry budget on the same bytes.
func Test_metaVerdictOf_noRetryOnCollectorRejection(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	var calls atomic.Int32
	agentGrpc := &agentGrpc{metaClient: rejectingMetaClient(&calls), agent: agent}

	err := agentGrpc.sendMetadata(apiMeta{id: 1, descriptor: "test.api"})
	require.Error(t, err)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Contains(t, err.Error(), "unsupported metadata", "the collector's reason must reach the log")

	err = agentGrpc.sendMetadata(stringMeta{id: 1, funcName: "test.error"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Equal(t, metaRejected, metaVerdictOf(err, 1), "a rejection must not be retried")
	assert.Equal(t, int32(2), calls.Load())
}

// A rejected id was already handed to the spans referencing it, so its cache
// entry must go, as it does when the send never lands -- but one retry delay
// later, not at once: an immediate release lets the very next span register
// the id again and meet the same rejection, one round trip per span.
func Test_sendMetaWorker_releasesCacheOnCollectorRejection(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	var calls atomic.Int32
	agent.agentGrpc = &agentGrpc{metaClient: rejectingMetaClient(&calls), agent: agent, retryDelay: 200 * time.Millisecond}

	apiKey := apiCacheKey{"test.api", apiTypeInvocation}
	apiCached := func() bool { _, ok := agent.apiCache.peek(apiKey); return ok }
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))
	assert.True(t, apiCached())

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	assert.Eventually(t, func() bool {
		return calls.Load() == 1
	}, 5*time.Second, 5*time.Millisecond, "the rejected item must be sent exactly once")
	assert.True(t, apiCached(), "the release waits out one retry delay")
	assert.Equal(t, 1, agent.metaRetry.length(), "the rejected item is parked, not re-sent")

	assert.Eventually(t, func() bool { return !apiCached() }, 5*time.Second, 5*time.Millisecond,
		"a rejected metadata send must release its cache entry once the delay is up")
	assert.Equal(t, int32(1), calls.Load(), "a parked release sends nothing")

	agent.signalShutdown()
	agent.workerWg.Wait()

	// ...so the next use re-registers the metadata and queues it again. The
	// request path is refused while stopping, so the phase is put back to
	// running through the test seam for that check.
	agent.enable.Store(true)
	assert.NotZero(t, agent.cacheSpanApi(apiKey.descriptor, apiKey.apiType))
	assert.True(t, apiCached())
	assert.Equal(t, 1, len(agent.metaChan))
}

// A batch skipped for want of a permit is data loss like a queue head-drop, so
// its spans are counted where reportSpanDrops looks.
func Test_spanGrpc_sendSpanBatch_skipCountsDrops(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	spanGrpc := newBoundedSpanGrpc(agent, nil)
	spanGrpc.concurrentRequestPermit <- struct{}{} // the single permit is taken

	spanGrpc.sendSpanBatchAsync([]*spanChunk{
		defaultSpan(agent).newEventChunk(true), defaultSpan(agent).newEventChunk(true),
	})

	assert.Equal(t, int64(2), agent.spanDrops.dropped.Load())
	assert.Len(t, spanGrpc.concurrentRequestPermit, 1, "a skipped batch releases no permit")
}

// The AnnotationApi fallback stays on the builder, not the span's annotations.
func TestSpanMessageBuilder_AnnotationApiFallbackIsBuilderLocal(t *testing.T) {
	span := defaultTestSpan()
	span.operationName = "op"
	span.apiId = 0
	span.NewSpanEvent("event")
	se := span.SpanEvent().(*spanEvent)
	se.apiId = 0
	span.EndSpanEvent()
	span.EndSpan()
	chunk, ok := span.agent.spanQueue.tryDequeue()
	if !assert.True(t, ok) {
		return
	}

	for i := 0; i < 2; i++ {
		msg := (&spanMessageBuilder{}).makePSpanMessage(chunk).GetSpan()
		if assert.Len(t, msg.Annotation, 1) {
			assert.Equal(t, "op", msg.Annotation[0].GetValue().GetStringValue())
		}
		if assert.Len(t, msg.SpanEvent[0].Annotation, 1) {
			assert.Equal(t, "event", msg.SpanEvent[0].Annotation[0].GetValue().GetStringValue())
		}
	}
	assert.Empty(t, span.annotations.values)
	assert.Empty(t, se.annotations.values)
}

// The dns resolver, unlike passthrough, parses the target itself, so every
// host shape the agent can be pointed at has to reach a listener through it:
// an IPv4 literal, a bracketed IPv6 literal (resolved with no lookup at all),
// and the default localhost (a name, resolved through /etc/hosts).
func Test_collectorTarget_dnsResolverDialsEveryHostShape(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		lis, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			t.Logf("host %s unavailable: %v", host, err)
			continue
		}
		srv := grpc.NewServer()
		go srv.Serve(lis)

		_, port, err := net.SplitHostPort(lis.Addr().String())
		require.NoError(t, err)
		portNum, err := strconv.Atoi(port)
		require.NoError(t, err)
		cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost(host), WithCollectorAgentPort(portNum))
		require.NoError(t, err)

		assert.Equal(t, "dns:///"+net.JoinHostPort(host, port), collectorTarget(cfg, serverAddr(cfg, CfgCollectorAgentPort)))

		conn, err := connectCollector(cfg, CfgCollectorAgentPort)
		require.NoError(t, err, "host %s", host)
		assert.True(t, waitUntilReady(context.Background(), conn, 5*time.Second, "target-test"), "host %s", host)
		conn.Close()
		srv.Stop()
	}
}

// The rollback lever: only the scheme changes, and the address the channel is
// given stays the bare host:port localIP probes.
func Test_collectorTarget_passthroughRollback(t *testing.T) {
	cfg, err := NewConfig(WithAppName("TestApp"), WithCollectorHost("::1"),
		WithCollectorAgentPort(9991), WithCollectorGrpcDnsResolverEnable(false))
	require.NoError(t, err)

	addr := serverAddr(cfg, CfgCollectorAgentPort)
	assert.Equal(t, "[::1]:9991", addr)
	assert.Equal(t, "passthrough:///[::1]:9991", collectorTarget(cfg, addr))
}

// ===========================================================================
// Locked invariants - behaviour pinned against the Java and C++ agents. The
// cross-agent rationale and references live in doc/development.md.
// ===========================================================================

// Test_CollectorPortDefaults locks the three collector ports.
func Test_CollectorPortDefaults(t *testing.T) {
	assert.Equal(t, 9991, cfgBaseMap[CfgCollectorAgentPort].defaultValue, "Java profiler.transport.grpc.agent.collector.port")
	assert.Equal(t, 9992, cfgBaseMap[CfgCollectorStatPort].defaultValue, "Java profiler.transport.grpc.stat.collector.port")
	assert.Equal(t, 9993, cfgBaseMap[CfgCollectorSpanPort].defaultValue, "Java profiler.transport.grpc.span.collector.port")
}

// Test_GrpcChannelDefaults locks connection and stream renewal off by default,
// as in the Java agent. Test_grpcChannelOptions_defaults pins the other channel
// defaults.
func Test_GrpcChannelDefaults(t *testing.T) {
	assert.Equal(t, 0, grpcConnectionMaxAge, "renewal off, as in Java")
	assert.Equal(t, 0, grpcStreamMaxAge, "renewal off, as in Java")
}

// Test_ReconnectBackoff locks the reconnect backoff constants: a x1.2 ramp
// from 3s to a 30s ceiling, randomized +/-30%.
func Test_ReconnectBackoff(t *testing.T) {
	assert.Equal(t, 3*time.Second, backOffInitialInterval)
	assert.Equal(t, 1.2, backOffMultiplier)
	assert.Equal(t, 30*time.Second, backOffMaxInterval)
	assert.Equal(t, 0.3, backOffJitter)
}

// Test_AgentInfoSchedule locks the AgentInfo refresh cadence. The retry
// interval deliberately differs from the Java agent's effective 300000ms
// (profiler.agentInfo.send.retry.interval): registration gates tracing in this
// agent and the C++ one, so both have to retry far more often.
// doc/development.md records that.
func Test_AgentInfoSchedule(t *testing.T) {
	assert.Equal(t, 24*60*60*1000, defaultAgentInfoRefreshInterval, "Java AgentInfoSender refresh interval")
	assert.Equal(t, 3, defaultAgentInfoMaxTryPerAttempt, "Java AgentInfoSender maxTryPerAttempt")
	assert.Equal(t, 3000, defaultAgentInfoSendRetryInterval, "matches the C++ agent, not Java's effective 300000ms - see doc/development.md")
}

// The int32 elapsed fields saturate instead of wrapping: a span of more than
// 24.8 days reported a negative elapsed.
func Test_makePSpan_elapsedSaturates(t *testing.T) {
	const thirtyDays = int64(30 * 24 * time.Hour / time.Millisecond)
	agent := newTestAgent(defaultConfig())
	span := newSampledSpan(agent, "op", "/rpc")
	span.elapsed = thirtyDays
	assert.Equal(t, int32(math.MaxInt32), (&spanMessageBuilder{}).makePSpan(span.newEventChunk(true)).GetSpan().GetElapsed())

	assert.Equal(t, int32(math.MaxInt32), clampToInt32(thirtyDays))
	assert.Equal(t, int32(math.MinInt32), clampToInt32(-thirtyDays))
	assert.Equal(t, int32(42), clampToInt32(42))
}

// Test_ParentInfoRequiresAParentAppName locks that PParentInfo
// is emitted only when parentAppName is non-empty. An acceptor host alone must
// not create an unnamed parent node.
func Test_ParentInfoRequiresAParentAppName(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	// An acceptor host alone must not produce a parent.
	orphan := newSampledSpan(agent, "op", "/rpc")
	orphan.acceptorHost = "api.example.com:8080"
	orphan.parentServiceName = "parent-service"
	orphan.NewSpanEvent("op")
	orphanSpan := (&spanMessageBuilder{}).makePSpan(orphan.newEventChunk(true)).GetSpan()
	assert.NotNil(t, orphanSpan.GetAcceptEvent(), "the accept event is always there")
	assert.Nil(t, orphanSpan.GetAcceptEvent().GetParentInfo(),
		"an acceptor host on its own must not invent a parent node")

	child := newSampledSpan(agent, "op", "/rpc")
	child.acceptorHost = "api.example.com:8080"
	child.parentAppName = "ParentApp"
	child.parentAppType = 1010
	child.parentServiceName = "parent-service"
	parent := (&spanMessageBuilder{}).makePSpan(child.newEventChunk(true)).GetSpan().GetAcceptEvent().GetParentInfo()
	if assert.NotNil(t, parent, "a named parent is described") {
		assert.Equal(t, "ParentApp", parent.GetParentApplicationName())
		assert.Equal(t, int32(1010), parent.GetParentApplicationType())
		assert.Equal(t, "parent-service", parent.GetParentServiceName())
		assert.Equal(t, "api.example.com:8080", parent.GetAcceptorHost())
	}
}

// A failed metadata send has three attempts, a one-second delay, and a
// 1000-entry queue. A rejected result is not retried; its cache entry is
// released after one retry delay.
func Test_MetadataRetryBudget(t *testing.T) {
	assert.Equal(t, 3, metaRetryMaxAttempts, "Java profiler.transport.grpc.metadata.sender.retry.max.count")
	assert.Equal(t, time.Second, metaRetryDelay, "Java profiler.transport.grpc.metadata.sender.retry.delay.millis")
	assert.Equal(t, 1000, metaRetryQueueSize,
		"port consensus: the retry schedule is bounded like the new-metadata queue (Java metadata.sender.executor.queue.size)")
	assert.Equal(t, 1000, defaultMetaQueueSize, "Java profiler.transport.grpc.metadata.sender.executor.queue.size")
	rejected := metaResult(&pb.PResult{Success: false, Message: "no"}, nil)
	assert.Equal(t, metaRejected, metaVerdictOf(rejected, 1),
		"port consensus: a PResult.success=false reply is not retried")
}

// length reports how many entries are scheduled; tests only.
func (q *metaRetryQueue) length() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}
