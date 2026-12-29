package pinpoint

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/pinpoint-apm/pinpoint-go-agent/v2/internal/protobuf"
	grpcmock "github.com/pinpoint-apm/pinpoint-go-agent/v2/internal/protobuf/mock"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	emptypb "google.golang.org/protobuf/types/known/emptypb"
)

func collectorDown() error {
	return status.Error(codes.Unavailable, "collector down")
}

// counter records how often a mocked call ran, without racing the worker
// goroutine the way reading testify's own call log would.
type counter struct{ n atomic.Int32 }

func (c *counter) count(mock.Arguments) { c.n.Add(1) }
func (c *counter) get() int32           { return c.n.Load() }

// The ping worker is the agent's liveness signal: a stream the collector broke
// must be closed and replaced, and the worker must go on using the replacement.
// It pings the replacement at once, not at the next 60s tick: the collector
// reports the agent as connected only from a session's first ping.
func Test_sendPingWorker_replacesStreamTheCollectorBroke(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	broken := newMockPingSession(t.Context().Done(), 0)
	broken.OnSend(mock.Anything).Return(collectorDown())
	broken.On("CloseSend").Return(nil)

	var pinged counter
	healthy := newMockPingSession(t.Context().Done(), 1)
	healthy.OnSend(mock.Anything).Run(pinged.count).Return(nil)
	healthy.On("CloseSend").Return(nil)

	client := grpcmock.NewMockAgentClient()
	client.OnPingSession(mock.Anything).Return(broken, nil).Once()
	client.OnPingSession(mock.Anything).Return(healthy, nil)
	agent.agentGrpc = &agentGrpc{agentClient: client, agent: agent}

	agent.workerWg.Add(1)
	go agent.superviseWorker("ping", agent.sendPingWorker)
	require.Eventually(t, func() bool { return pinged.get() == 1 }, 2*time.Second, 2*time.Millisecond, "the stream that replaced the broken one to be pinged at once")

	agent.signalShutdown()
	agent.workerWg.Wait()

	client.AssertNumberOfCalls(t, "PingSession", 2)
	broken.AssertNumberOfCalls(t, "Send", 1)
	broken.AssertNumberOfCalls(t, "CloseSend", 1)
	// Shutdown closes whichever stream the worker is holding, so this is what
	// proves it adopted the replacement rather than keeping the dead one.
	healthy.AssertNumberOfCalls(t, "Send", 1)
	healthy.AssertNumberOfCalls(t, "CloseSend", 1)
}

// pingCollector is the collector's side of the ping sessions. It logs when each
// one is opened and pinged, as the time since the collector started.
type pingCollector struct {
	pb.AgentClient // never called; the ping worker only opens ping sessions
	start          time.Time
	onPing         func(*pingSession) // what the collector does with a ping

	mu       sync.Mutex
	sessions int
	events   []string
}

func (c *pingCollector) PingSession(ctx context.Context, _ ...grpc.CallOption) (pb.Agent_PingSessionClient, error) {
	c.mu.Lock()
	c.sessions++
	s := &pingSession{collector: c, id: c.sessions, answers: make(chan func(), 2)}
	c.mu.Unlock()
	s.ctx, s.end = context.WithCancelCause(ctx)
	c.log("open", s)
	return s, nil
}

func (c *pingCollector) log(event string, s *pingSession) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, fmt.Sprintf("%v %s %d", time.Since(c.start), event, s.id))
}

func (c *pingCollector) logged() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.events...)
}

// pingSession ends as a grpc-go stream does, whether end or the agent's cancel
// ended it: Send fails with io.EOF, and only Recv says why.
type pingSession struct {
	grpc.ClientStream // never called; the agent only uses the methods below
	collector         *pingCollector
	id                int
	ctx               context.Context
	end               context.CancelCauseFunc
	answers           chan func() // each runs in Recv, which then returns a pong
}

func (s *pingSession) Context() context.Context { return s.ctx }
func (s *pingSession) CloseSend() error         { return nil }

func (s *pingSession) Send(*pb.PPing) error {
	if s.ctx.Err() != nil {
		return io.EOF
	}
	s.collector.log("ping", s)
	s.collector.onPing(s)
	return nil
}

func (s *pingSession) Recv() (*pb.PPing, error) {
	select {
	case answer := <-s.answers:
		answer()
		return &pb.PPing{}, nil
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	}
}

// startPingWorker runs the ping worker against a collector that does onPing with
// every ping. For a synctest bubble, whose clock makes the 60s tick exact and
// free, and which fails a test that leaves a receive goroutine behind.
func startPingWorker(onPing func(*pingSession)) (*agent, *pingCollector) {
	agent := newTestAgent(defaultConfig())
	collector := &pingCollector{start: time.Now(), onPing: onPing}
	agent.agentGrpc = &agentGrpc{agentClient: collector, agent: agent}
	agent.workerWg.Add(1)
	go agent.superviseWorker("ping", agent.sendPingWorker)
	return agent, collector
}

// The collector shows the agent as shut down from the moment a session ends to
// the first ping of the next one. So a session that breaks between two pings is
// replaced at the next 5s check, and a replacement is pinged as it opens. Only
// an answer earns that: a collector that fails or ignores the pings gets one new
// session per 60s tick, plus the one that replaces the first.
func Test_sendPingWorker_sessionTimeline(t *testing.T) {
	pong := func() {}
	for _, tc := range []struct {
		name   string
		onPing func(*pingSession)
		want   []string
		errors int // "send ping" lines: one per failed ping, none for an idle break
	}{
		{
			name: "an answered session breaks, its replacement's ping fails",
			onPing: func(s *pingSession) {
				switch s.id {
				case 1:
					s.answers <- pong
					time.AfterFunc(12*time.Second, func() { s.end(collectorDown()) })
				case 2:
					s.end(collectorDown())
				default:
					s.answers <- pong
				}
			},
			want: []string{
				"0s open 1", "0s ping 1",
				"15s open 2", "15s ping 2",
				"1m0s open 3", "1m0s ping 3",
				"2m0s ping 3",
			},
			errors: 1,
		},
		{
			name:   "every ping fails",
			onPing: func(s *pingSession) { s.end(collectorDown()) },
			want: []string{
				"0s open 1", "0s ping 1", "0s open 2", "0s ping 2",
				"1m0s open 3", "1m0s ping 3",
				"2m0s open 4", "2m0s ping 4",
			},
			errors: 4,
		},
		{
			name:   "no ping is answered",
			onPing: func(*pingSession) {},
			want: []string{
				"0s open 1", "0s ping 1", "5s open 2", "5s ping 2",
				"1m0s open 3", "1m0s ping 3",
				"2m0s open 4", "2m0s ping 4",
			},
			errors: 4,
		},
		{
			// The session is still open, so there is nothing to replace before
			// the tick, whose ping then has nobody left to receive its answer.
			name: "receive panics on an answered session",
			onPing: func(s *pingSession) {
				s.answers <- pong
				if s.id == 1 {
					s.answers <- func() { time.Sleep(12 * time.Second); panic("ping receive exploded") }
				}
			},
			want: []string{
				"0s open 1", "0s ping 1",
				"1m0s ping 1", "1m0s open 2", "1m0s ping 2",
				"2m0s ping 2",
			},
			errors: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				defer captureLogAt(&log, logrus.ErrorLevel)()

				agent, collector := startPingWorker(tc.onPing)
				time.Sleep(130 * time.Second)
				synctest.Wait()
				assert.Equal(t, tc.want, collector.logged())

				agent.signalShutdown()
				agent.workerWg.Wait()
				assert.Equal(t, tc.errors, strings.Count(log.String(), "send ping"), log.String())
			})
		})
	}
}

// A shutdown that begins while a ping waits for its answer waits out that one
// alone: the session opened in its place is not pinged.
func Test_sendPingWorker_shutdownWaitsForOnePingOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, collector := startPingWorker(func(*pingSession) {})
		time.Sleep(2 * time.Second)
		agent.signalShutdown()
		agent.workerWg.Wait()
		assert.Equal(t, sendStreamTimeOut, time.Since(collector.start))
	})
}

// A collector outage must not wedge the batch sender: the failed batches give
// their concurrency permits back and the batches behind them still go out.
func Test_sendSpanBatchWorker_resumesAfterCollectorOutage(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.spanQueue = newSpanQueue(4)

	var delivered counter
	client := grpcmock.NewMockSpanClient()
	client.OnSendSpanBatch(mock.Anything, mock.Anything).
		Return((*pb.PSpanResultBatch)(nil), collectorDown()).Twice()
	client.OnSendSpanBatch(mock.Anything, mock.Anything).
		Run(delivered.count).Return(&pb.PSpanResultBatch{}, nil)

	agent.spanGrpc = newMockSpanGrpc(agent)
	agent.spanGrpc.spanClient = client
	agent.spanGrpc.batchSize = 1 // one chunk per batch keeps the count exact
	agent.spanGrpc.batchCollectDeadline = time.Millisecond
	agent.spanGrpc.concurrentRequestPermit = make(chan struct{}, 2)

	for i := 0; i < 4; i++ {
		require.True(t, agent.spanQueue.enqueue(newTestSpanChunk(agent)))
	}
	agent.spanQueue.close()

	agent.workerWg.Add(1)
	go agent.superviseWorker("span batch", agent.sendSpanBatchWorker)
	agent.workerWg.Wait()

	client.AssertNumberOfCalls(t, "SendSpanBatch", 4)
	assert.EqualValues(t, 2, delivered.get(), "the batches after the outage are delivered")
	assert.Empty(t, agent.spanGrpc.concurrentRequestPermit, "every batch returns its permit, failed ones included")
}

// The stat stream is long-lived, so a single failed send has to cost one
// reconnect and no statistics: the batch that hit the failure is re-sent on
// the replacement, and the one behind it follows.
func Test_sendStatsWorker_reopensStreamAfterSendErrorAndResumes(t *testing.T) {
	agent := newTestAgent(defaultConfig())
	agent.statChan = make(chan *pb.PStatMessage, 4)

	broken := committable(grpcmock.NewMockStat_SendAgentStatClient())
	broken.OnSend(mock.Anything).Return(collectorDown())
	broken.OnCloseAndRecv().Return(&emptypb.Empty{}, nil)

	var stats counter
	healthy := committable(grpcmock.NewMockStat_SendAgentStatClient())
	healthy.OnSend(mock.Anything).Run(stats.count).Return(nil)
	healthy.OnCloseAndRecv().Return(&emptypb.Empty{}, nil)

	client := grpcmock.NewMockStatClient()
	client.OnSendAgentStat(mock.Anything).Return(broken, nil).Once()
	client.OnSendAgentStat(mock.Anything).Return(healthy, nil)
	agent.statGrpc = &statGrpc{statClient: client, agent: agent, maxSendMsgSize: agent.config.Int(CfgCollectorGrpcMaxSendMessageSize)}

	agent.statChan <- makePAgentStatBatch([]*pb.PAgentStat{agent.stats.getStats()})
	agent.statChan <- makePAgentStatBatch([]*pb.PAgentStat{agent.stats.getStats()})

	agent.workerWg.Add(1)
	go agent.superviseWorker("send stats", agent.sendStatsWorker)
	require.Eventually(t, func() bool { return stats.get() == 2 }, 2*time.Second, 2*time.Millisecond, "the replacement stat stream to carry both batches")

	agent.signalShutdown()
	agent.workerWg.Wait()

	broken.AssertNumberOfCalls(t, "Send", 1)
	healthy.AssertNumberOfCalls(t, "Send", 2)
	client.AssertNumberOfCalls(t, "SendAgentStat", 2)
}

func Test_sendStatsWorker_drainsLastUrlStatDuringShutdown(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgHttpUrlStatEnable, true)
	agent := newTestAgent(cfg)
	agent.statChan = make(chan *pb.PStatMessage, 4)

	entered := make(chan struct{})
	release := make(chan struct{})
	var sent counter
	stream := committable(grpcmock.NewMockStat_SendAgentStatClient())
	stream.OnSend(mock.Anything).Run(func(mock.Arguments) {
		if sent.n.Add(1) == 1 {
			close(entered)
			<-release
		}
	}).Return(nil)
	stream.OnCloseAndRecv().Return(&emptypb.Empty{}, nil)
	client := grpcmock.NewMockStatClient()
	client.OnSendAgentStat(mock.Anything).Return(stream, nil)
	agent.statGrpc = &statGrpc{statClient: client, agent: agent, maxSendMsgSize: agent.config.Int(CfgCollectorGrpcMaxSendMessageSize)}

	agent.statChan <- &pb.PStatMessage{}
	agent.startWorkers([]worker{{name: "send stats", body: agent.sendStatsWorker, start: true}})
	<-entered
	agent.urlStats.add(&urlStat{
		entry:   &UrlStatEntry{Url: "/shutdown"},
		endTime: time.Now(),
		elapsed: 1,
	})

	done := make(chan struct{})
	go func() {
		agent.Shutdown()
		close(done)
	}()
	<-agent.spanQueue.done
	close(release)
	<-done

	assert.EqualValues(t, 2, sent.get(), "the final URL stat is drained before shutdown returns")
	assert.Empty(t, agent.statChan)
}

// superviseWorker recovers a panicked worker body and runs it again, so the
// stream the panicked body was holding has to be closed on that path too:
// nothing else closes it, the collector kept it open, and the restarted body
// was free to open another on top of it. Each worker owns its stream through a
// defer for exactly this case.
func Test_workers_closeTheirStreamOnThePanicPath(t *testing.T) {
	t.Run("ping", func(t *testing.T) {
		agent := newTestAgent(defaultConfig())

		stream := newMockPingSession(t.Context().Done(), 0)
		stream.OnSend(mock.Anything).Run(func(mock.Arguments) { panic("ping send exploded") }).Return(nil)
		stream.On("CloseSend").Return(nil)

		client := grpcmock.NewMockAgentClient()
		client.OnPingSession(mock.Anything).Return(stream, nil)
		agent.agentGrpc = &agentGrpc{agentClient: client, agent: agent}

		assert.Panics(t, agent.sendPingWorker)
		stream.AssertNumberOfCalls(t, "CloseSend", 1)
	})

	t.Run("command", func(t *testing.T) {
		agent := newTestAgent(defaultConfig())

		// The command worker's stream outlives a whole loop of handler calls,
		// so its close sits in serveCommandStream - the scope the panic unwinds.
		stream := committable(grpcmock.NewMockProfilerCommandService_HandleCommandV2Client())
		stream.OnRecv().Run(func(mock.Arguments) { panic("command handler exploded") }).Return(nil, nil)
		stream.On("CloseSend").Return(nil)

		client := grpcmock.NewMockProfilerCommandServiceClient()
		client.OnHandleCommandV2(mock.Anything).Return(stream, nil)
		agent.cmdGrpc = &cmdGrpc{cmdClient: client, agent: agent, atcStreams: atcStreams{agent: agent}}

		assert.Panics(t, func() { agent.serveCommandStream(0) })
		stream.AssertNumberOfCalls(t, "CloseSend", 1)
	})
}

// A collector that accepts the command stream and then immediately closes it
// leaves the channel READY, so the reconnect back-off is the only thing keeping
// this loop from opening streams continuously inside the host application --
// and a shutdown must not have to wait it out.
func Test_runCommandService_pacesReconnectsAndStopsPromptly(t *testing.T) {
	agent := newTestAgent(defaultConfig())

	stream := committable(grpcmock.NewMockProfilerCommandService_HandleCommandV2Client())
	stream.OnRecv().Return((*pb.PCmdRequest)(nil), collectorDown())
	stream.On("CloseSend").Return(nil)

	var opened counter
	client := grpcmock.NewMockProfilerCommandServiceClient()
	client.OnHandleCommandV2(mock.Anything).Run(opened.count).Return(stream, nil)
	agent.cmdGrpc = &cmdGrpc{cmdClient: client, agent: agent, atcStreams: atcStreams{agent: agent}}

	agent.workerWg.Add(1)
	go agent.superviseWorker("command", agent.runCommandService)

	// The first attempt runs at once; the second waits out backOffSleep(0),
	// which is at least 2.1s. A hot loop would show up here as a large count.
	time.Sleep(300 * time.Millisecond)
	assert.EqualValues(t, 1, opened.get(), "a rejected stream must not be retried hot")

	stopped := make(chan struct{})
	go func() { agent.workerWg.Wait(); close(stopped) }()
	agent.signalShutdown()

	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown must interrupt the reconnect back-off instead of waiting it out")
	}
}

// streamMaxAgeForTest is the Collector.Grpc.StreamMaxAge the renewal
// scenarios below run with. It has to be long enough that the first send
// cannot outlive it: the worker opens the stream and then re-checks the age
// before every send, so a 1 ms age turned any scheduling hiccup before the
// first send into an extra renewal, and a count of three where these tests
// assert two. Jitter is +/-10% and the sleeps are twice this, so both sides
// keep a wide margin.
const streamMaxAgeForTest = 50

// Stream renewal is the normal path, not the outage path: a worker swaps an
// aged stream for a new one between two sends, so no send fails and both are
// delivered.
func Test_sendStatsWorker_renewsAgedStream(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgCollectorGrpcStreamMaxAge, streamMaxAgeForTest)
	agent := newTestAgent(cfg)
	agent.statChan = make(chan *pb.PStatMessage, 4)

	var sent counter
	stream := committable(grpcmock.NewMockStat_SendAgentStatClient())
	stream.OnSend(mock.Anything).Run(sent.count).Return(nil)
	stream.OnCloseAndRecv().Return(&emptypb.Empty{}, nil)

	client := grpcmock.NewMockStatClient()
	client.OnSendAgentStat(mock.Anything).Return(stream, nil)
	agent.statGrpc = &statGrpc{statClient: client, agent: agent, maxSendMsgSize: agent.config.Int(CfgCollectorGrpcMaxSendMessageSize)}

	agent.workerWg.Add(1)
	go agent.superviseWorker("send stats", agent.sendStatsWorker)

	agent.statChan <- makePAgentStatBatch([]*pb.PAgentStat{agent.stats.getStats()})
	require.Eventually(t, func() bool { return sent.get() == 1 }, 2*time.Second, 2*time.Millisecond, "the first batch to be sent")
	time.Sleep(2 * streamMaxAgeForTest * time.Millisecond)
	agent.statChan <- makePAgentStatBatch([]*pb.PAgentStat{agent.stats.getStats()})
	require.Eventually(t, func() bool { return sent.get() == 2 }, 2*time.Second, 2*time.Millisecond, "the second batch to be sent")

	agent.signalShutdown()
	agent.workerWg.Wait()

	client.AssertNumberOfCalls(t, "SendAgentStat", 2)
	stream.AssertNumberOfCalls(t, "CloseAndRecv", 2)
}

// The command worker waits in Recv, so its max age is the stream deadline. When
// it runs out the worker must reopen at once -- a renewal is not a failure, so
// the reconnect back-off that paces failed streams does not apply.
func Test_runCommandService_renewsAgedStreamWithoutBackOff(t *testing.T) {
	cfg := defaultConfig()
	cfg.Set(CfgCollectorGrpcStreamMaxAge, 20)
	agent := newTestAgent(cfg)

	// Each HandleCommandV2 hands its context over so that Recv, like the real
	// stream, returns once the deadline set on that context passes.
	contexts := make(chan context.Context, 16)
	stream := committable(grpcmock.NewMockProfilerCommandService_HandleCommandV2Client())
	stream.OnRecv().Run(func(mock.Arguments) {
		ctx := <-contexts
		<-ctx.Done()
	}).Return((*pb.PCmdRequest)(nil), context.DeadlineExceeded)
	stream.On("CloseSend").Return(nil)

	var opened counter
	client := grpcmock.NewMockProfilerCommandServiceClient()
	client.OnHandleCommandV2(mock.Anything).Run(func(args mock.Arguments) {
		opened.count(args)
		contexts <- args.Get(0).(context.Context)
	}).Return(stream, nil)
	agent.cmdGrpc = &cmdGrpc{cmdClient: client, agent: agent, atcStreams: atcStreams{agent: agent}}

	agent.workerWg.Add(1)
	go agent.superviseWorker("command", agent.runCommandService)

	// backOffSleep(0) is at least 2.1s, so three streams inside the 2s Eventually
	// window can only mean the renewals skipped the back-off.
	require.Eventually(t, func() bool { return opened.get() >= 3 }, 2*time.Second, 2*time.Millisecond, "the command stream to be renewed twice")

	agent.enable.Store(false)
	agent.signalShutdown()
	agent.workerWg.Wait()
}

// A collector outage saturates the span queue, and the loss has to be visible
// in the log rather than only in dropCount(): the producers just bump their
// shard counter, so it is the worker that has to warn.
func Test_spanWorkers_warnAboutSaturatedQueue(t *testing.T) {
	const queueCap, enqueued = 4, 6

	// The queue is filled and closed up front, so the worker drains exactly
	// queueCap chunks and exits - several report calls, one warning.
	fill := func(agent *agent) {
		for i := 0; i < enqueued; i++ {
			require.True(t, agent.spanQueue.enqueue(newTestSpanChunk(agent)))
		}
		require.EqualValues(t, enqueued-queueCap, agent.spanQueue.dropCount(),
			"test must overflow the queue")
		agent.spanQueue.close()
	}

	agent := newTestAgent(defaultConfig())
	agent.spanQueue = newSpanQueue(queueCap)

	client := grpcmock.NewMockSpanClient()
	client.OnSendSpanBatch(mock.Anything, mock.Anything).
		Return(&pb.PSpanResultBatch{}, nil)
	agent.spanGrpc = newMockSpanGrpc(agent)
	agent.spanGrpc.spanClient = client
	agent.spanGrpc.batchSize = 1 // one cycle per chunk, so the poll repeats
	agent.spanGrpc.batchCollectDeadline = time.Millisecond
	agent.spanGrpc.concurrentRequestPermit = make(chan struct{}, 2)

	var buf bytes.Buffer
	defer captureWarnLog(&buf)()

	fill(agent)
	assert.Empty(t, buf.String(), "the producer path must not log")

	agent.workerWg.Add(1)
	go agent.superviseWorker("batch", agent.sendSpanBatchWorker)
	agent.workerWg.Wait()

	assert.Equal(t, 1, strings.Count(buf.String(), "span drops:"),
		"the worker must warn once per report interval, not once per cycle")
	assert.Contains(t, buf.String(),
		fmt.Sprintf("span drops: %d in total, %d overwritten by span queue overflow (max queue size %d), 0 dropped by the batch sender",
			enqueued-queueCap, enqueued-queueCap, queueCap))
}

// A collector outage must not turn metadata drops into metadata inflow. The
// old retry waited for the channel inside the goroutine holding the permit, so
// four failed sends pinned every permit, the worker parked on the permit
// acquisition, metaChan overflowed, the head-drop released the dropped item's
// cache entry, and the next span registered the same item again. Now a failed
// send parks in the retry schedule and hands its permit back at once, so with
// the collector down for the whole test:
//
//	(a) the worker never stalls -- every item queued reaches the collector once,
//	(b) new metadata is not starved by the retries piling up, since the
//	    schedule has its own budget and metaChan drops nothing,
//	(c) only the items the full schedule evicted lose their cache entry; the
//	    parked ones stay registered.
func Test_sendMetaWorker_outageDoesNotAmplifyThroughCacheRelease(t *testing.T) {
	const retryCap = 8
	const items = 3 * retryCap

	agent := newTestAgent(defaultConfig())
	agent.metaRetry.capacity = retryCap

	var sent counter
	client := grpcmock.NewMockMetadataClient()
	client.OnRequestApiMetaData(mock.Anything, mock.Anything).Run(sent.count).Return((*pb.PResult)(nil), collectorDown())
	// The delay is never reached, so nothing is re-sent and nothing exhausts
	// its budget: the only cache releases left are the schedule's evictions.
	agent.agentGrpc = &agentGrpc{metaClient: client, agent: agent, retryDelay: time.Hour}

	agent.workerWg.Add(1)
	go agent.superviseWorker("meta", agent.sendMetaWorker)

	descriptor := func(i int) string { return fmt.Sprintf("test.api.%d", i) }
	late := descriptor(items)
	cached := func(i int) bool {
		_, ok := agent.apiCache.peek(apiCacheKey{descriptor(i), apiTypeInvocation})
		return ok
	}
	for i := 0; i < items; i++ {
		require.NotZero(t, agent.cacheSpanApi(descriptor(i), apiTypeInvocation))
	}

	// (a) and (b): three schedules' worth of failures, each sent exactly once.
	assert.Eventually(t, func() bool { return sent.get() == items }, 5*time.Second, time.Millisecond,
		"every queued item must be attempted while the collector is down, got %d", sent.get())
	assert.Eventually(t, func() bool { return len(agent.metaChan) == 0 }, time.Second, time.Millisecond)
	assert.Zero(t, agent.metaDrops.dropped.Load(), "the retries must not overflow metaChan")

	// A registration arriving mid-outage is still sent at once.
	require.NotZero(t, agent.cacheSpanApi(late, apiTypeInvocation))
	assert.Eventually(t, func() bool { return sent.get() == items+1 }, 5*time.Second, time.Millisecond,
		"new metadata must not wait behind the retries")

	// (c): the schedule holds retryCap items; every other one was evicted and
	// released, and nothing that is still parked has lost its entry.
	assert.Equal(t, retryCap, agent.metaRetry.length())
	assert.EqualValues(t, items+1-retryCap, agent.metaRetryDrops.dropped.Load())
	released := 0
	for i := 0; i <= items; i++ { // the late registration is items
		if !cached(i) {
			released++
		}
	}
	assert.Equal(t, items+1-retryCap, released, "only the evicted items release their cache entry")
	agent.metaRetry.mu.Lock()
	for _, parked := range agent.metaRetry.items {
		api := parked.md.(apiMeta)
		_, ok := agent.apiCache.peek(apiCacheKey{api.descriptor, api.apiType})
		assert.True(t, ok, "%s is parked for retry and must stay registered", api.descriptor)
	}
	agent.metaRetry.mu.Unlock()

	agent.signalShutdown()
	assert.True(t, waitTimeout(&agent.workerWg, time.Second), "the worker must not wait out the retry delay")
	assert.EqualValues(t, items+1, sent.get(), "no send after the stop signal")
}
