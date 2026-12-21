package ppgrpc

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/pinpoint-apm/pinpoint-go-agent/v2"
	"github.com/pinpoint-apm/pinpoint-go-agent/v2/test/pptest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
)

// serveBoth runs a call with incoming metadata md through both server
// interceptors and returns the tracer each handler received.
func serveBoth(t *testing.T, md metadata.MD) (unary, stream pinpoint.Tracer) {
	t.Helper()
	ctx := metadata.NewIncomingContext(context.Background(), md)

	_, err := UnaryServerInterceptor()(ctx, "request",
		&grpc.UnaryServerInfo{FullMethod: "/testapp.Hello/Greet"},
		func(ctx context.Context, _ interface{}) (interface{}, error) {
			unary = pinpoint.FromContext(ctx)
			return nil, nil
		})
	require.NoError(t, err)

	err = StreamServerInterceptor()(nil, &fakeServerStream{ctx: ctx},
		&grpc.StreamServerInfo{FullMethod: "/testapp.Hello/Stream"},
		func(_ interface{}, s grpc.ServerStream) error {
			stream = pinpoint.FromContext(s.Context())
			return nil
		})
	require.NoError(t, err)
	return unary, stream
}

// The agent takes a server span's endpoint from the Pinpoint-Host header a
// traced client sends. A call from an untraced client - a health-check
// stream, a background poll - has none, so the server interceptors record the
// call's :authority, the address the client dialed, as the HTTP server
// records the request's Host. A call that carries the header keeps it.
func TestServerInterceptors_EndPoint(t *testing.T) {
	pptest.StartAgent(t)

	// What the client interceptor puts on the wire. Its Pinpoint-Host is the
	// destination it recorded, which a proxy or a rewritten authority can
	// make differ from the :authority that reaches the server.
	caller := pinpoint.GetAgent().NewSpanTracer("caller", "/caller")
	defer caller.EndSpan()
	outgoing, event := newClientTracer(
		pinpoint.NewContext(context.Background(), caller), "/testapp.Hello/Greet", "localhost:8080")
	event.EndSpanEvent()
	traced, _ := metadata.FromOutgoingContext(outgoing)
	traced = metadata.Join(traced, metadata.Pairs(":authority", "tablet:16100"))

	for _, tc := range []struct {
		name string
		md   metadata.MD
		want string
	}{
		{"untraced client: the :authority", metadata.Pairs(":authority", "tablet:16100"), "tablet:16100"},
		{"traced client: Pinpoint-Host", traced, "localhost:8080"},
		{"empty Pinpoint-Host: the :authority", metadata.Pairs(":authority", "tablet:16100", pinpoint.HeaderHost, ""), "tablet:16100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unary, stream := serveBoth(t, tc.md)
			assert.Equal(t, tc.want, pptest.SpanOf(t, unary)["EndPoint"], "unary")
			assert.Equal(t, tc.want, pptest.SpanOf(t, stream)["EndPoint"], "stream")
		})
	}
}

// The :authority comes from grpc-go's server transport, which fills it from
// the client's dial target (or a Host header) and rejects a call with
// neither, so an untraced call over a real connection records it.
func TestUnaryServerInterceptor_RealCallRecordsTheAuthority(t *testing.T) {
	pptest.StartAgent(t)

	var tracer pinpoint.Tracer
	capture := func(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		tracer = pinpoint.FromContext(ctx)
		return handler(ctx, req)
	}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(UnaryServerInterceptor(), capture))
	healthpb.RegisterHealthServer(server, health.NewServer())
	go server.Serve(listener)
	t.Cleanup(func() { server.Stop(); listener.Close() })

	cc, err := grpc.NewClient("passthrough:///tablet.example:16100",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { cc.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = healthpb.NewHealthClient(cc).Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)

	require.NotNil(t, tracer, "the server interceptor did not run")
	assert.Equal(t, "tablet.example:16100", pptest.SpanOf(t, tracer)["EndPoint"])
}
