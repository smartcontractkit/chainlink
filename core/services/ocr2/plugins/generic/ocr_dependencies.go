package generic

import (
	"context"
	"errors"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
)

// NewOCRNetwork returns the networking the node lends a capability that runs its own OCR oracle: its peer's. The peer
// wrapper only has a peer once it is started, so the peer is read when asked.
func NewOCRNetwork(peerWrapper *ocrcommon.SingletonPeerWrapper) func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, error) {
	return func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, error) {
		if !peerWrapper.IsStarted() {
			return nil, errors.New("peer wrapper not started")
		}

		return peerWrapper.Peer2, nil
	}
}
