package generic

import (
	"context"
	"errors"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
)

// NewOCRNetwork returns the networking the node lends a capability that runs its own OCR oracles: its peer's endpoints
// for OCR 3 and for OCR 3.1. The OCR 3.1 endpoints only open on a node with [P2P] EnableExperimentalRageP2P. The peer
// wrapper only has a peer once it is started, so the peer is read when asked.
func NewOCRNetwork(peerWrapper *ocrcommon.SingletonPeerWrapper) func(context.Context) (
	ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error) {
	return func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error) {
		if !peerWrapper.IsStarted() {
			return nil, nil, errors.New("peer wrapper not started")
		}

		return peerWrapper.Peer2, peerWrapper.Peer3_1, nil
	}
}
