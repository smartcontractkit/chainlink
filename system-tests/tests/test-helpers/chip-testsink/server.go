package testsinkminimal

import (
	"context"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	chippb "github.com/smartcontractkit/chainlink-common/pkg/chipingress/pb"
)

type PublishFn = func(ctx context.Context, event *pb.CloudEvent) (*chippb.PublishResponse, error)

const listenerReadyTimeout = 5 * time.Second

// Config defines how the test sink listens.
type Config struct {
	// gRPC listen address for ChipIngress, e.g. ":9090".
	GRPCListen string

	// Optional upstream Chip Ingress endpoint to forward to.
	// If empty, no pass-through is performed.
	UpstreamEndpoint string

	PublishFunc PublishFn

	// NoAckFunc, if set, is called for every event received via PublishBatchNoAck
	// with the RPC's incoming metadata (chainlink-domain, x-include-nop-info, …).
	// Domain emitters always use PublishBatchNoAck, so this is the hook for
	// asserting domain routing. If nil, events fall back to PublishFunc.
	NoAckFunc func(ctx context.Context, md metadata.MD, event *pb.CloudEvent) error

	// Started optionally receives a signal once the gRPC listener is bound.
	Started chan<- struct{}

	// ActualAddr optionally receives the resolved listen address after binding.
	ActualAddr chan<- string
}

// Server implements the ChipIngress gRPC service + a tiny HTTP API.
type Server struct {
	cfg Config

	grpcServer *grpc.Server

	chippb.UnimplementedChipIngressServer

	// Optional pass-through client.
	upstream chippb.ChipIngressClient
}

// NewServer constructs a new test sink.
func NewServer(cfg Config) (*Server, error) {
	s := &Server{
		cfg: cfg,
	}

	// gRPC server
	s.grpcServer = grpc.NewServer()

	// Register ChipIngress service implementation on this server.
	chippb.RegisterChipIngressServer(s.grpcServer, s)

	// Optional upstream (pass-through)
	if cfg.UpstreamEndpoint != "" {
		conn, err := grpc.NewClient(cfg.UpstreamEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, fmt.Errorf("dial upstream chip ingress: %w", err)
		}
		s.upstream = chippb.NewChipIngressClient(conn)
	}

	return s, nil
}

// Run starts the gRPC server and blocks until it exits.
func (s *Server) Run() error {
	lc := &net.ListenConfig{}
	lis, err := lc.Listen(context.Background(), "tcp", s.cfg.GRPCListen)
	if err != nil {
		return fmt.Errorf("gRPC listen: %w", err)
	}

	addr := lis.Addr().String()
	log.Printf("[chip-testsink] binding gRPC listener on %s", addr)
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.grpcServer.Serve(lis)
	}()
	if err := waitForListenerReady(addr, listenerReadyTimeout); err != nil {
		s.grpcServer.Stop()
		return err
	}
	notifyAddr(s.cfg.ActualAddr, addr)
	notifyStarted(s.cfg.Started)

	if s.cfg.UpstreamEndpoint != "" {
		log.Printf("[chip-testsink] Forwarding to upstream Chip Ingress endpoint: %s", s.cfg.UpstreamEndpoint)
	}

	// Wait for first error.
	return <-errCh
}

//
// ===== gRPC: ChipIngressServer implementation =====
//

// Publish implements chippb.ChipIngressServer.Publish.
//
// Adjust the signature if your generated interface differs.
func (s *Server) Publish(ctx context.Context, event *pb.CloudEvent) (*chippb.PublishResponse, error) {
	go func() {
		if s.cfg.UpstreamEndpoint != "" {
			forwardCtx, cancelFn := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancelFn()
			_, err := s.upstream.Publish(forwardCtx, event)
			if err != nil {
				log.Printf("failed to forward to upstream: %v", err)
			}
		}
	}()

	return s.cfg.PublishFunc(ctx, event)
}

// PublishBatch implements chippb.ChipIngressServer.PublishBatch.
func (s *Server) PublishBatch(ctx context.Context, batch *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
	if batch == nil || len(batch.Events) == 0 {
		return &chippb.PublishResponse{}, nil
	}

	go func() {
		if s.cfg.UpstreamEndpoint == "" {
			return
		}

		forwardCtx, cancelFn := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelFn()
		_, err := s.upstream.PublishBatch(forwardCtx, batch)
		if err != nil {
			log.Printf("failed to forward batch to upstream: %v", err)
		}
	}()

	for _, event := range batch.Events {
		if _, err := s.cfg.PublishFunc(ctx, event); err != nil {
			return nil, fmt.Errorf("publish batch: event %s: %w", event.GetId(), err)
		}
	}

	return &chippb.PublishResponse{}, nil
}

// PublishBatchNoAck implements chippb.ChipIngressServer.PublishBatchNoAck.
// Domain emitters always use this RPC. Like chip-ingress, it answers each event
// with a positional result (nil error = accepted): an empty response would make
// the caller's per-message fate accounting count events as failed.
func (s *Server) PublishBatchNoAck(ctx context.Context, batch *chippb.CloudEventBatch) (*chippb.PublishResponse, error) {
	if batch == nil || len(batch.Events) == 0 {
		return &chippb.PublishResponse{Results: []*chippb.PublishResult{}}, nil
	}

	md, _ := metadata.FromIncomingContext(ctx)
	go func() {
		if s.cfg.UpstreamEndpoint == "" {
			return
		}
		forwardCtx, cancelFn := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelFn()
		forwardCtx = metadata.NewOutgoingContext(forwardCtx, md.Copy())
		_, err := s.upstream.PublishBatchNoAck(forwardCtx, batch)
		if err != nil {
			log.Printf("failed to forward no-ack batch to upstream: %v", err)
		}
	}()

	results := make([]*chippb.PublishResult, len(batch.Events))
	for i, event := range batch.Events {
		results[i] = &chippb.PublishResult{EventId: event.GetId()}
		var err error
		if s.cfg.NoAckFunc != nil {
			err = s.cfg.NoAckFunc(ctx, md, event)
		} else if s.cfg.PublishFunc != nil {
			_, err = s.cfg.PublishFunc(ctx, event)
		}
		if err != nil {
			results[i].Error = &chippb.PublishError{Reason: err.Error()}
		}
	}
	return &chippb.PublishResponse{Results: results}, nil
}

func (s *Server) Shutdown(ctx context.Context) {
	s.grpcServer.GracefulStop()
	log.Println("[chip-testsink] Server shutdown")
}

func waitForListenerReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		dialer := &net.Dialer{Timeout: 250 * time.Millisecond}
		conn, err := dialer.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			log.Printf("[chip-testsink] gRPC listener ready on %s", addr)
			return nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("listener on %s not ready", addr)
	}
	return fmt.Errorf("timeout waiting for listener readiness: %w", lastErr)
}

func notifyStarted(ch chan<- struct{}) {
	if ch == nil {
		return
	}

	select {
	case ch <- struct{}{}:
	default:
	}
}

func notifyAddr(ch chan<- string, addr string) {
	if ch == nil || addr == "" {
		return
	}

	select {
	case ch <- addr:
	default:
	}
}
