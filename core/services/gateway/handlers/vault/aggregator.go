package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	vaultcommon "github.com/smartcontractkit/chainlink-common/pkg/capabilities/actions/vault"
	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaultutils"
)

var errSignedPayloadRequestIDMismatch = errors.New("signed payload request id mismatch")

type baseAggregator struct {
	capabilitiesRegistry capabilitiesRegistry
	metrics              *metrics
	donID                string
	// nodeSignaturesEnabled gates enforcement of per-node response signatures.
	// When nil (tests) or closed, quorum validation behaves as before.
	nodeSignaturesEnabled limits.GateLimiter
	// vaultHandlerDonID scopes registry lookup when several vault DONs exist.
	//
	// Source: gateway job TOML [[gatewayConfig.ShardedDONs]] DonName (see deployment/cre/jobs/pkg/gateway_job.go),
	// loaded as ShardedDONConfig.DonName and passed through as the handler's default DON name
	// (newHandlerWithAuthorizer: dons.DONs[0].DonName).
	//
	// Matching: capabilities.DON.Name when non-empty (v2), else decimal capabilities.DON.ID string (v1 sync).
	vaultHandlerDonID string
}

func methodSupportsSignedOCRValidation(method string) bool {
	switch method {
	case vaulttypes.MethodSecretsCreate,
		vaulttypes.MethodSecretsUpdate,
		vaulttypes.MethodSecretsDelete,
		vaulttypes.MethodSecretsList:
		return true
	default:
		return false
	}
}

func (a *baseAggregator) Aggregate(ctx context.Context, l logger.Logger, requestID string, resps map[string]jsonrpc.Response[json.RawMessage], currResp *jsonrpc.Response[json.RawMessage]) (*jsonrpc.Response[json.RawMessage], error) {
	don, err := a.donForVaultCapability(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get DON for vault capability: %w", err)
	}

	if methodSupportsSignedOCRValidation(currResp.Method) {
		currResp, err = a.validateUsingSignatures(ctx, l, don.DON, don.Nodes, requestID, currResp)
		if err == nil {
			return currResp, nil
		}

		l.Debugw("failed to validate signatures, falling back to quorum aggregation", "error", err)
	}

	currResp, err = a.validateUsingQuorum(ctx, don.DON, don.Nodes, resps, l)
	if err != nil {
		return nil, fmt.Errorf("failed to validate using quorum: %w", err)
	}

	return currResp, nil
}

func (a *baseAggregator) donForVaultCapability(ctx context.Context) (*capabilities.DONWithNodes, error) {
	dons, err := a.capabilitiesRegistry.DONsForCapability(ctx, vaultcommon.CapabilityID)
	if err != nil {
		return nil, err
	}
	if len(dons) == 0 {
		return nil, fmt.Errorf("no DON found for vault capability %s", vaultcommon.CapabilityID)
	}
	if len(dons) == 1 {
		don := dons[0]
		return &don, nil
	}

	handlerDonID := strings.TrimSpace(a.vaultHandlerDonID)
	if handlerDonID == "" {
		return nil, fmt.Errorf("multiple DONs (%d) host vault capability %s but vault handler DonId is empty; set ShardedDONConfig.DonName so DONConfig.DonId matches the vault DON name or id in the registry (%s)",
			len(dons), vaultcommon.CapabilityID, summarizeVaultRegistryDONs(dons))
	}

	var matches []capabilities.DONWithNodes
	for i := range dons {
		d := dons[i]
		if vaultDONMatchesHandlerDonID(&d.DON, handlerDonID) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("multiple DONs (%d) host vault capability %s but none match vault handler DonId %q; registry has %s",
			len(dons), vaultcommon.CapabilityID, a.vaultHandlerDonID, summarizeVaultRegistryDONs(dons))
	case 1:
		d := matches[0]
		return &d, nil
	default:
		return nil, fmt.Errorf("%d DONs match vault handler DonId %q for vault capability %s", len(matches), a.vaultHandlerDonID, vaultcommon.CapabilityID)
	}
}

// vaultDONMatchesHandlerDonID reports whether don is the vault DON this handler is configured for.
// handlerDonID is vaultHandlerDonID (jobspec DonName / DONConfig.DonId); see struct comment.
func vaultDONMatchesHandlerDonID(don *capabilities.DON, handlerDonID string) bool {
	if don.Name != "" {
		return don.Name == handlerDonID
	}
	return strconv.FormatUint(uint64(don.ID), 10) == handlerDonID
}

func summarizeVaultRegistryDONs(dons []capabilities.DONWithNodes) string {
	var b strings.Builder
	for i, d := range dons {
		if i > 0 {
			b.WriteString("; ")
		}
		_, _ = fmt.Fprintf(&b, "name=%q id=%d", d.DON.Name, d.DON.ID)
	}
	return b.String()
}

// verifyNodeSignature checks that resp carries a node signature over its own
// envelope digest, bound to its request ID (see vaulttypes.NodeSignaturePayload),
// that recovers to a member of the vault DON signer set. Nodes sign with their
// OCR2 onchain (report-signing) key, whose address is the node's registry Signer
// entry, so a valid member signature both proves the response originated from a
// DON node and authenticates its contents for this request.
//
// The full digest is used rather than a.sha: a.sha strips OCR report signatures,
// which the node signature covers.
func verifyNodeSignature(resp *jsonrpc.Response[json.RawMessage], memberAddrs map[common.Address]struct{}) (digest string, signer common.Address, sig []byte, ok bool) {
	if len(resp.NodeSignatures) == 0 {
		return "", common.Address{}, nil, false
	}
	digest, err := resp.Digest()
	if err != nil {
		return "", common.Address{}, nil, false
	}
	sig = resp.NodeSignatures[0]
	signer, err = vaulttypes.RecoverNodeSigner(vaulttypes.NodeSignatureRequestIDFromPrefixed(resp.Method, resp.ID), digest, sig)
	if err != nil {
		return "", common.Address{}, nil, false
	}
	if _, ok := memberAddrs[signer]; !ok {
		return "", common.Address{}, nil, false
	}
	return digest, signer, sig, true
}

func (a *baseAggregator) requireNodeSignatures(ctx context.Context) (bool, error) {
	if a.nodeSignaturesEnabled == nil {
		return false, nil
	}
	open, err := a.nodeSignaturesEnabled.IsOpen(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to evaluate vault node signatures gate: %w", err)
	}
	return open, nil
}

func nodeSignerSet(nodes []capabilities.Node) map[common.Address]struct{} {
	memberAddrs := make(map[common.Address]struct{}, len(nodes))
	for _, n := range nodes {
		memberAddrs[common.BytesToAddress(n.Signer[0:20])] = struct{}{}
	}
	return memberAddrs
}

func (a *baseAggregator) validateUsingQuorum(ctx context.Context, don capabilities.DON, nodes []capabilities.Node, resps map[string]jsonrpc.Response[json.RawMessage], l logger.Logger) (*jsonrpc.Response[json.RawMessage], error) {
	requiredQuorum := int(2*don.F + 1)

	if len(resps) < requiredQuorum {
		return nil, errInsufficientResponsesForQuorum
	}

	requireNodeSigs, err := a.requireNodeSignatures(ctx)
	if err != nil {
		return nil, err
	}

	var memberAddrs map[common.Address]struct{}
	if requireNodeSigs {
		memberAddrs = nodeSignerSet(nodes)
	}

	shaToCount := map[string]int{}
	// Node signatures are keyed by full envelope digest: responses in the same
	// a.sha group can differ in their OCR report signatures, and a node
	// signature only verifies against the exact envelope it was made over.
	sigsByDigest := map[string][][]byte{}
	// Each signer counts once per a.sha group, so a node can't pad quorum by
	// replaying another member's signature.
	signersBySha := map[string]map[common.Address]struct{}{}
	verified := map[string]bool{}
	maxShaToCount := 0
	for nodeAddr, r := range resps {
		sha, err := a.sha(&r)
		if err != nil {
			l.Errorw("failed to compute digest of response during quorum validation, skipping...", "error", err)
			continue
		}

		if requireNodeSigs {
			digest, signer, sig, ok := verifyNodeSignature(&r, memberAddrs)
			if !ok {
				l.Warnw("dropping response with missing or invalid node signature", "nodeAddr", nodeAddr, "sha", sha)
				continue
			}
			if _, seen := signersBySha[sha][signer]; seen {
				l.Warnw("dropping response with duplicate node signer", "nodeAddr", nodeAddr, "signer", signer, "sha", sha)
				continue
			}
			if signersBySha[sha] == nil {
				signersBySha[sha] = map[common.Address]struct{}{}
			}
			signersBySha[sha][signer] = struct{}{}
			sigsByDigest[digest] = append(sigsByDigest[digest], sig)
			verified[nodeAddr] = true
		}

		shaToCount[sha]++
		if shaToCount[sha] > maxShaToCount {
			maxShaToCount = shaToCount[sha]
		}
	}

	var qualifiedDigests []string
	for sha, n := range shaToCount {
		if n >= requiredQuorum {
			qualifiedDigests = append(qualifiedDigests, sha)
		}
	}
	if len(qualifiedDigests) > 0 {
		slices.Sort(qualifiedDigests)
		want := qualifiedDigests[0]
		for _, k := range slices.Sorted(maps.Keys(resps)) {
			if requireNodeSigs && !verified[k] {
				continue
			}
			r := resps[k]
			sha, err := a.sha(&r)
			if err != nil || sha != want {
				continue
			}
			out := r
			if requireNodeSigs {
				digest, err := r.Digest()
				if err != nil {
					continue
				}
				out.NodeSignatures = sigsByDigest[digest]
			}
			return &out, nil
		}
	}

	remainingResponses := len(don.Members) - len(resps)
	if maxShaToCount+remainingResponses < requiredQuorum {
		l.Warnw("quorum unattainable for request", "requiredQuorum", requiredQuorum, "remainingResponses", remainingResponses, "maxShaToCount", maxShaToCount, "remainingResponses", remainingResponses, "allResponses", resps)
		return nil, errors.New(errQuorumUnobtainable.Error() + ". RequiredQuorum=" + strconv.Itoa(requiredQuorum) + ". maxShaToCount=" + strconv.Itoa(maxShaToCount) + " remainingResponses=" + strconv.Itoa(remainingResponses))
	}

	return nil, errInsufficientResponsesForQuorum
}

func (a *baseAggregator) unmarshal(r io.Reader, to any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	return d.Decode(to)
}

// sha computes a hash of the response, taking into account that when a response
// contains signatures, they should be computed from the hash computation as they are not guaranteed
// to be identical.
func (a *baseAggregator) sha(resp *jsonrpc.Response[json.RawMessage]) (string, error) {
	// Case: No result so therefore no signatures. Early exit.
	if resp.Result == nil {
		return resp.Digest()
	}

	r := &vaulttypes.SignedOCRResponse{}
	err := json.Unmarshal(*resp.Result, r)
	if err != nil {
		return "", err
	}

	// Case: Result has no signatures. Early exit.
	if len(r.Signatures) == 0 {
		return resp.Digest()
	}

	// Case: We have signatures. In this case we copy the response,
	// zeroing out the signatures, and take the resulting digest.
	b, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}

	copied := &jsonrpc.Response[json.RawMessage]{}
	err = json.Unmarshal(b, copied)
	if err != nil {
		return "", err
	}

	r.Signatures = nil
	rawMessage, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	copied.Result = (*json.RawMessage)(&rawMessage)
	return copied.Digest()
}

func (a *baseAggregator) recordSignedPayloadRequestIDMismatch(ctx context.Context) {
	a.metrics.requestInternalError.Add(ctx, 1, metric.WithAttributes(
		attribute.String("don_id", a.donID),
		attribute.String("error", "signed_payload_request_id_mismatch"),
	))
}

func (a *baseAggregator) validateUsingSignatures(ctx context.Context, l logger.Logger, don capabilities.DON, nodes []capabilities.Node, requestID string, resp *jsonrpc.Response[json.RawMessage]) (*jsonrpc.Response[json.RawMessage], error) {
	if resp.Result == nil {
		if resp.Error != nil {
			return nil, errors.New("response has an error, cannot validate signatures. Error: " + resp.Error.Error())
		}
		return nil, errors.New("response result and error both are is nil: cannot validate signatures")
	}

	r := &vaulttypes.SignedOCRResponse{}
	err := a.unmarshal(bytes.NewReader(*resp.Result), r)
	if err != nil {
		return nil, err
	}

	signers := []common.Address{}
	for _, n := range nodes {
		signers = append(signers, common.BytesToAddress(n.Signer[0:20]))
	}

	err = vaulttypes.ValidateSignatures(r, signers, int(don.F+1))
	if err != nil {
		return nil, fmt.Errorf("failed to validate signatures: %w", err)
	}

	payloadRequestID, err := vaultutils.SignedPayloadRequestID(resp.Method, r.Payload)
	if err != nil {
		l.Errorw("failed to read signed payload request id, discarding response", "requestID", requestID, "method", resp.Method, "error", err)
		a.recordSignedPayloadRequestIDMismatch(ctx)
		return nil, fmt.Errorf("%w: %w", errSignedPayloadRequestIDMismatch, err)
	}
	// Temporarily tolerate signed OCR reports from vault nodes that have not upgraded to
	// include requestId in the signed payload. Once all vault nodes are upgraded, the
	// gateway should start rejecting responses with a missing requestId.
	// https://smartcontract-it.atlassian.net/browse/CRE-4875
	if payloadRequestID != "" && payloadRequestID != requestID {
		logger.Sugared(l).Criticalw("signed payload request id mismatch, discarding response", "requestID", requestID, "signedPayloadRequestID", payloadRequestID, "method", resp.Method)
		a.recordSignedPayloadRequestIDMismatch(ctx)
		return nil, errSignedPayloadRequestIDMismatch
	}

	return resp, nil
}
