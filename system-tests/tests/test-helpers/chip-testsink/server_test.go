package testsinkminimal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	chippb "github.com/smartcontractkit/chainlink-common/pkg/chipingress/pb"
)

func batchOf(ids ...string) *chippb.CloudEventBatch {
	events := make([]*pb.CloudEvent, 0, len(ids))
	for _, id := range ids {
		events = append(events, &pb.CloudEvent{Id: id, Source: "ccip.telemetry.head-report", Type: "telem.HeadReportRequest"})
	}
	return &chippb.CloudEventBatch{Events: events}
}

func domainContext() context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"chainlink-domain", "ccip",
		"x-include-nop-info", "pubkey-1",
	))
}

// The no-ack handler must answer each event with a positional result and pass
// the RPC's metadata through: domain emitters' fate accounting depends on the
// former, domain-routing assertions on the latter.
func TestPublishBatchNoAckPositionalResultsAndMetadata(t *testing.T) {
	t.Parallel()
	var gotMD metadata.MD
	var gotIDs []string
	s := &Server{cfg: Config{
		NoAckFunc: func(_ context.Context, md metadata.MD, event *pb.CloudEvent) error {
			gotMD = md
			gotIDs = append(gotIDs, event.GetId())
			return nil
		},
	}}

	resp, err := s.PublishBatchNoAck(domainContext(), batchOf("e1", "e2"))
	if err != nil {
		t.Fatalf("PublishBatchNoAck: %v", err)
	}
	if len(resp.Results) != 2 {
		t.Fatalf("want 2 positional results, got %d", len(resp.Results))
	}
	for i, want := range []string{"e1", "e2"} {
		if resp.Results[i].EventId != want {
			t.Errorf("results[%d].EventId = %q, want %q", i, resp.Results[i].EventId, want)
		}
		if resp.Results[i].Error != nil {
			t.Errorf("results[%d].Error = %v, want nil", i, resp.Results[i].Error)
		}
	}
	if len(gotIDs) != 2 || gotIDs[0] != "e1" || gotIDs[1] != "e2" {
		t.Errorf("events received = %v, want [e1 e2]", gotIDs)
	}
	if got := gotMD.Get("chainlink-domain"); len(got) != 1 || got[0] != "ccip" {
		t.Errorf("chainlink-domain = %v, want [ccip]", got)
	}
	if got := gotMD.Get("x-include-nop-info"); len(got) != 1 || got[0] != "pubkey-1" {
		t.Errorf("x-include-nop-info = %v, want [pubkey-1]", got)
	}
}

func TestPublishBatchNoAckFallsBackToPublishFunc(t *testing.T) {
	t.Parallel()
	var gotIDs []string
	s := &Server{cfg: Config{
		PublishFunc: func(_ context.Context, event *pb.CloudEvent) (*chippb.PublishResponse, error) {
			gotIDs = append(gotIDs, event.GetId())
			return &chippb.PublishResponse{}, nil
		},
	}}

	if _, err := s.PublishBatchNoAck(domainContext(), batchOf("e1")); err != nil {
		t.Fatalf("PublishBatchNoAck: %v", err)
	}
	if len(gotIDs) != 1 || gotIDs[0] != "e1" {
		t.Errorf("PublishFunc received %v, want [e1]", gotIDs)
	}
}

func TestPublishBatchNoAckPerEventErrors(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: Config{
		NoAckFunc: func(_ context.Context, _ metadata.MD, event *pb.CloudEvent) error {
			if event.GetId() == "e2" {
				return errors.New("invalid event")
			}
			return nil
		},
	}}

	resp, err := s.PublishBatchNoAck(domainContext(), batchOf("e1", "e2"))
	if err != nil {
		t.Fatalf("PublishBatchNoAck: %v", err)
	}
	if resp.Results[0].Error != nil {
		t.Errorf("results[0].Error = %v, want nil (accepted)", resp.Results[0].Error)
	}
	if resp.Results[1].Error == nil || resp.Results[1].Error.GetReason() != "invalid event" {
		t.Errorf("results[1].Error = %v, want the per-event rejection", resp.Results[1].Error)
	}
}

type recordingNoAckClient struct {
	chippb.ChipIngressClient
	md     metadata.MD
	called chan struct{}
}

func (c *recordingNoAckClient) PublishBatchNoAck(ctx context.Context, _ *chippb.CloudEventBatch, _ ...grpc.CallOption) (*chippb.PublishResponse, error) {
	c.md, _ = metadata.FromOutgoingContext(ctx)
	close(c.called)
	return &chippb.PublishResponse{}, nil
}

func TestPublishBatchNoAckForwardsMetadataUpstream(t *testing.T) {
	t.Parallel()
	client := &recordingNoAckClient{called: make(chan struct{})}
	s := &Server{cfg: Config{UpstreamEndpoint: "upstream"}, upstream: client}

	if _, err := s.PublishBatchNoAck(domainContext(), batchOf("e1")); err != nil {
		t.Fatalf("PublishBatchNoAck: %v", err)
	}
	select {
	case <-client.called:
	case <-time.After(time.Second):
		t.Fatal("upstream PublishBatchNoAck was not called")
	}
	if got := client.md.Get("chainlink-domain"); len(got) != 1 || got[0] != "ccip" {
		t.Errorf("upstream chainlink-domain = %v, want [ccip]", got)
	}
	if got := client.md.Get("x-include-nop-info"); len(got) != 1 || got[0] != "pubkey-1" {
		t.Errorf("upstream x-include-nop-info = %v, want [pubkey-1]", got)
	}
}

func TestPublishBatchNoAckEmptyBatch(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: Config{}}

	resp, err := s.PublishBatchNoAck(domainContext(), batchOf())
	if err != nil {
		t.Fatalf("PublishBatchNoAck: %v", err)
	}
	if len(resp.Results) != 0 {
		t.Errorf("want 0 results, got %d", len(resp.Results))
	}
}
