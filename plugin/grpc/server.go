// Package ppgrpc instruments the grpc/grpc-go package (https://github.com/grpc/grpc-go).
//
// This package instruments gRPC servers and clients.
// To instrument a gRPC server, use UnaryServerInterceptor and StreamServerInterceptor.
//
//	grpcServer := grpc.NewServer(
//	    grpc.UnaryInterceptor(ppgrpc.UnaryServerInterceptor()),
//	    grpc.StreamInterceptor(ppgrpc.StreamServerInterceptor()),
//	)
//
// ppgrpc's server interceptor adds the pinpoint.Tracer to the gRPC server handler's context.
// By using the pinpoint.FromContext function, this tracer can be obtained.
//
//	func (s *Server) UnaryCallUnaryReturn(ctx context.Context, msg *testapp.Greeting) (*testapp.Greeting, error) {
//	    tracer := pinpoint.FromContext(ctx)
//	    tracer.NewSpanEvent("gRPC Server Handler").EndSpanEvent()
//	    return &testapp.Greeting{Msg: "hi"}, nil
//	}
//
// To instrument a gRPC client, use UnaryClientInterceptor and StreamClientInterceptor.
//
//	conn, err := grpc.NewClient(
//	    "localhost:8080",
//	    grpc.WithTransportCredentials(insecure.NewCredentials()),
//	    grpc.WithUnaryInterceptor(ppgrpc.UnaryClientInterceptor()),
//	    grpc.WithStreamInterceptor(ppgrpc.StreamClientInterceptor()),
//	)
//
// It is necessary to pass the context containing the pinpoint.Tracer to grpc.Client.
//
//	client := testapp.NewHelloClient(conn)
//	client.UnaryCallUnaryReturn(pinpoint.NewContext(context.Background(), tracer), greeting)
package ppgrpc

import (
	"context"
	"strings"

	"github.com/pinpoint-apm/pinpoint-go-agent/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

type serverStream struct {
	grpc.ServerStream
	context context.Context
}

func (s *serverStream) Context() context.Context {
	return s.context
}

// distributedTracingContextReaderMD reads header values straight off the
// incoming context: metadata.FromIncomingContext copies the caller's whole MD
// - a map, a lowered key string and a value slice per header - only to serve
// the ten point lookups tracing needs.
type distributedTracingContextReaderMD struct {
	ctx context.Context
}

// Get reports a metadata key carried with an empty value as present: the trace
// continues across a hop whose Pinpoint-SpanID was blanked rather than dropped.
func (m distributedTracingContextReaderMD) Get(key string) (string, bool) {
	if v := metadata.ValueFromIncomingContext(m.ctx, loweredKey(key)); len(v) > 0 {
		return v[0], true
	}
	return "", false
}

// loweredHeaderKeys pre-lowers the pinpoint header names once: metadata keys
// are stored lowercase, so a lowered key takes ValueFromIncomingContext's
// direct map hit, where a mixed-case one costs an allocation or a scan of the
// whole MD per lookup.
var loweredHeaderKeys = func() map[string]string {
	m := make(map[string]string)
	for k := range pinpoint.InjectedHeaders() {
		m[k] = strings.ToLower(k)
	}
	return m
}()

func loweredKey(key string) string {
	if l, ok := loweredHeaderKeys[key]; ok {
		return l
	}
	return strings.ToLower(key)
}

// startSpan starts the server span, or reuses the tracer an outer layer (an
// interceptor registered twice) already put in the context: one request is one span, as
// in the Java agent (DefaultTraceFactory.checkAndGet). The nested view
// records this layer's span event and error on the existing span and leaves
// EndSpan to the owner.
func startSpan(ctx context.Context, rpcName string) pinpoint.Tracer {
	if existing := pinpoint.FromContext(ctx); existing != pinpoint.NoopTracer() {
		pinpoint.Log("grpc").Debugf("context already carries a tracer (%s): reusing it instead of starting a second span", rpcName)
		return pinpoint.NestedTracer(existing)
	}
	reader := distributedTracingContextReaderMD{ctx}
	tracer := pinpoint.GetAgent().NewSpanTracerWithReader("gRPC Server", rpcName, reader)
	tracer.Span().SetServiceType(pinpoint.ServiceTypeGrpcServer)
	// remoteAddr formats the peer address; an unsampled span would discard it.
	if tracer.IsSampled() {
		tracer.Span().SetRemoteAddress(remoteAddr(ctx))
		if ep := authorityEndPoint(ctx); ep != "" {
			tracer.Span().SetEndPoint(ep)
		}
	}

	return tracer
}

// authorityEndPoint returns the call's :authority - the address the client
// dialed - when the call carries no Pinpoint-Host, and "" when it does. The
// span takes its endpoint from that header, which only a traced client sends,
// so a call from an untraced one (a health-check stream, a background poll)
// recorded none; the HTTP server records the request's Host the same way.
// grpc-go's server transport fills :authority from a Host header and rejects a
// call with neither.
func authorityEndPoint(ctx context.Context) string {
	if host := metadata.ValueFromIncomingContext(ctx, loweredKey(pinpoint.HeaderHost)); len(host) > 0 && host[0] != "" {
		return ""
	}
	if authority := metadata.ValueFromIncomingContext(ctx, ":authority"); len(authority) > 0 {
		return authority[0]
	}
	return ""
}

func remoteAddr(ctx context.Context) (addr string) {
	addr = ""
	// A nil Addr is legal - peer.Peer's own String handles it - and a custom
	// net.Conn whose RemoteAddr is nil puts one there; grpc-go recovers no
	// handler panic, so the process went down with it.
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		addr = p.Addr.String()
	}
	return pinpoint.RemoteHost(addr)
}

// UnaryServerInterceptor returns a grpc.UnaryServerInterceptor ready to instrument
// and adds the pinpoint.Tracer to the grpc.UnaryHandler's context.
// By using the pinpoint.FromContext function, this tracer can be obtained.
func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if !pinpoint.GetAgent().Enable() {
			return handler(ctx, req)
		}

		tracer := startSpan(ctx, info.FullMethod)
		defer tracer.EndSpan()
		defer tracer.NewSpanEvent(info.FullMethod).EndSpanEvent()

		ctx = pinpoint.NewContext(ctx, tracer)
		resp, err := handler(ctx, req)
		tracer.Span().SetError(err)
		return resp, err
	}
}

const unknownServiceEvent = "grpc.UnknownServiceHandler()"

// StreamServerInterceptor returns a grpc.StreamServerInterceptor ready to instrument
// and adds the pinpoint.Tracer to the grpc.StreamHandler's context.
// By using the pinpoint.FromContext function, this tracer can be obtained.
func StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !pinpoint.GetAgent().Enable() {
			return handler(srv, stream)
		}

		tracer := startSpan(stream.Context(), info.FullMethod)
		defer tracer.EndSpan()
		// The event name keys the agent's API metadata cache. A stream that
		// grpc.UnknownServiceHandler serves comes with a nil srv and the
		// client's raw :path as FullMethod, up to the 16 MiB header limit, so
		// it gets a fixed name; the span's rpcName still carries the method.
		event := info.FullMethod
		if srv == nil {
			event = unknownServiceEvent
		}
		defer tracer.NewSpanEvent(event).EndSpanEvent()

		ctx := pinpoint.NewContext(stream.Context(), tracer)
		wrappedStream := &serverStream{stream, ctx}
		err := handler(srv, wrappedStream)
		tracer.Span().SetError(err)
		return err
	}
}
