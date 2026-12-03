package libocrprobe

import (
	"context"
	"encoding/binary"
	"sync"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"
)

// hook is called by the toy plugin on entry to every method, after the call is recorded. It may block (a gate) or
// return an error (an injected fault).
type hook func(ctx context.Context, oracle int, method string, seqNr uint64) error

// toyFactory builds toyPlugins. It keeps each oracle's ReadOnlyKeyValueState so the test can read committed state
// from outside the plugin, as a plugin's own background goroutine would.
type toyFactory struct {
	oracle int
	rec    *recorder
	hook   hook

	mu sync.Mutex
	kv ocr3_1types.ReadOnlyKeyValueState // the latest plugin instance's state
}

var _ ocr3_1types.ReportingPluginFactory2[struct{}] = (*toyFactory)(nil)

// latestKV returns the state given to the latest plugin instance.
func (f *toyFactory) latestKV() ocr3_1types.ReadOnlyKeyValueState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.kv
}

func (f *toyFactory) NewReportingPlugin(_ context.Context, _ ocr3types.ReportingPluginConfig, _ ocr3_1types.BlobBroadcastFetcher, kv ocr3_1types.ReadOnlyKeyValueState) (ocr3_1types.ReportingPlugin[struct{}], ocr3_1types.ReportingPluginInfo, error) {
	f.mu.Lock()
	f.kv = kv
	f.mu.Unlock()
	return &toyPlugin{oracle: f.oracle, rec: f.rec, hook: f.hook}, ocr3_1types.ReportingPluginInfo1{
		Name: "libocrprobe",
		Limits: ocr3_1types.ReportingPluginLimits{
			MaxQueryBytes:                                   64,
			MaxObservationBytes:                             64,
			MaxReportsPlusPrecursorBytes:                    64,
			MaxReportBytes:                                  64,
			MaxReportCount:                                  1,
			MaxKeyValueModifiedKeys:                         1,
			MaxKeyValueModifiedKeysPlusValuesBytes:          64,
			MaxBlobPayloadBytes:                             64,
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 64,
			MaxPerOracleUnexpiredBlobCount:                  1,
		},
	}, nil
}

// counterKey holds the seqNr of the last state transition, so the state changes every round.
var counterKey = []byte("n")

// toyPlugin does almost nothing: it records every call, writes the seqNr in StateTransition, and makes no reports.
// Everything the test controls goes through hook.
type toyPlugin struct {
	oracle int
	rec    *recorder
	hook   hook
}

func (p *toyPlugin) enter(ctx context.Context, method string, seqNr uint64) error {
	p.rec.add(event{oracle: p.oracle, kind: "call", method: method, seqNr: seqNr})
	return p.hook(ctx, p.oracle, method, seqNr)
}

func (p *toyPlugin) Query(context.Context, uint64, ocr3_1types.KeyValueStateReader, ocr3_1types.BlobBroadcastFetcher) (types.Query, error) {
	return nil, nil
}

func (p *toyPlugin) Observation(ctx context.Context, seqNr uint64, _ types.AttributedQuery, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobBroadcastFetcher) (types.Observation, error) {
	if err := p.enter(ctx, "Observation", seqNr); err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint64(nil, seqNr), nil
}

func (p *toyPlugin) ValidateObservation(context.Context, uint64, types.AttributedQuery, types.AttributedObservation, ocr3_1types.KeyValueStateReader, ocr3_1types.BlobFetcher) error {
	return nil
}

func (p *toyPlugin) ObservationQuorum(_ context.Context, _ uint64, _ types.AttributedQuery, aos []types.AttributedObservation, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher) (bool, error) {
	return len(aos) >= 2*fFaulty+1, nil
}

func (p *toyPlugin) StateTransition(ctx context.Context, seqNr uint64, _ types.AttributedQuery, _ []types.AttributedObservation, kv ocr3_1types.KeyValueStateReadWriter, _ ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	if err := p.enter(ctx, "StateTransition", seqNr); err != nil {
		return nil, err
	}
	if err := kv.Write(counterKey, binary.BigEndian.AppendUint64(nil, seqNr)); err != nil {
		return nil, err
	}
	return ocr3_1types.ReportsPlusPrecursor{}, nil
}

func (p *toyPlugin) Committed(ctx context.Context, seqNr uint64, _ ocr3_1types.KeyValueStateReader) error {
	return p.enter(ctx, "Committed", seqNr)
}

func (p *toyPlugin) Reports(context.Context, uint64, ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[struct{}], error) {
	return nil, nil
}

func (p *toyPlugin) ShouldAcceptAttestedReport(context.Context, uint64, ocr3types.ReportWithInfo[struct{}]) (bool, error) {
	return false, nil
}

func (p *toyPlugin) ShouldTransmitAcceptedReport(context.Context, uint64, ocr3types.ReportWithInfo[struct{}]) (bool, error) {
	return false, nil
}

func (p *toyPlugin) Close() error { return nil }
