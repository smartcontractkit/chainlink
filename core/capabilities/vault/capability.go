package vault

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	vaultcommon "github.com/smartcontractkit/chainlink-common/pkg/capabilities/actions/vault"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/requests"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaultutils"
)

var _ capabilities.ExecutableCapability = (*Capability)(nil)

// getSecretsUserError wraps a pre-OCR GetSecrets validation failure as a
// public user-origin caperrors.Error so its classification survives the
// remote-capability boundary (the server drops non-caperrors messages) and
// downstream consumers attribute the failure to the user. A limit breach maps
// to LimitExceeded, other structural rejections to InvalidArgument. The
// messages are safe to expose: the gateway write path returns identical ones.
func getSecretsUserError(err error) caperrors.Error {
	if _, ok := errors.AsType[limits.ErrorBoundLimited[int]](err); ok {
		return caperrors.NewPublicUserError(err, caperrors.LimitExceeded)
	}
	return caperrors.NewPublicUserError(err, caperrors.InvalidArgument)
}

type Capability struct {
	lggr                 logger.Logger
	clock                clockwork.Clock
	expiresAfter         time.Duration
	handler              *requests.Handler[*vaulttypes.Request, *vaulttypes.Response]
	capabilitiesRegistry registry.CapabilitiesRegistry
	publicKey            *LazyPublicKey
	lifecycle            *RequestLifecycleTracker
	zoneBRestrictor      *zoneBRestrictor
	directReader         *LazyDirectSecretsReader
	// encryptOnlyEnabled, when open, makes GetPublicKey return only the stable
	// encrypt-only sub-key (Group/G_bar/H, without the per-recipient HArray that
	// changes on every DKG reshare), so encrypt-only consumers (e.g. the CRE CLI)
	// are unaffected by reshares.
	encryptOnlyEnabled limits.GateLimiter
	*RequestValidator
}

func (s *Capability) Start(ctx context.Context) error {
	if err := s.handler.Start(ctx); err != nil {
		return fmt.Errorf("error starting vault DON request handler: %w", err)
	}

	closeHandler := func() {
		ierr := s.handler.Close()
		if ierr != nil {
			s.lggr.Errorw("error closing vault DON request handler after failed registration", "err", ierr)
		}
	}

	err := s.capabilitiesRegistry.Add(ctx, s)
	if err != nil {
		closeHandler()
		return fmt.Errorf("error registering vault capability: %w", err)
	}

	return nil
}

func (s *Capability) Close() error {
	err := s.capabilitiesRegistry.Remove(context.Background(), vaultcommon.CapabilityID)
	if err != nil {
		err = fmt.Errorf("error unregistering vault capability: %w", err)
	}

	ierr := s.handler.Close()
	if ierr != nil {
		err = errors.Join(err, fmt.Errorf("error closing vault DON request handler: %w", ierr))
	}

	if lerr := s.RequestValidator.Close(); lerr != nil {
		err = errors.Join(err, fmt.Errorf("error closing request validator: %w", lerr))
	}

	if lerr := s.zoneBRestrictor.close(); lerr != nil {
		err = errors.Join(err, lerr)
	}

	if lerr := s.encryptOnlyEnabled.Close(); lerr != nil {
		err = errors.Join(err, fmt.Errorf("error closing encrypt-only gate limiter: %w", lerr))
	}

	return err
}

func (s *Capability) Info(_ context.Context) (capabilities.CapabilityInfo, error) {
	return capabilities.NewCapabilityInfo(vaultcommon.CapabilityID, capabilities.CapabilityTypeAction, "Vault Capability")
}

func (s *Capability) RegisterToWorkflow(_ context.Context, _ capabilities.RegisterToWorkflowRequest) error {
	// Left unimplemented as this method will never be called
	// for this capability
	return nil
}

func (s *Capability) UnregisterFromWorkflow(_ context.Context, _ capabilities.UnregisterFromWorkflowRequest) error {
	// Left unimplemented as this method will never be called
	// for this capability
	return nil
}

func (s *Capability) Execute(ctx context.Context, request capabilities.CapabilityRequest) (capabilities.CapabilityResponse, error) {
	ctx = request.Metadata.ContextWithCRE(ctx)
	if request.Payload == nil {
		return capabilities.CapabilityResponse{}, errors.New("capability does not support v1 requests")
	}

	if request.Method != vaulttypes.MethodSecretsGet {
		return capabilities.CapabilityResponse{}, errors.New("unsupported method: can only call GetSecrets via capability interface")
	}

	// Reject GetSecrets reads from a restricted zone-b workflow DON before the
	// request enters the OCR queue, so non-allowlisted owners get a deterministic
	// rejection and zone-a / gateway paths are unaffected.
	if err := s.zoneBRestrictor.enforce(ctx, request.Metadata.WorkflowDonID); err != nil {
		return capabilities.CapabilityResponse{}, err
	}

	r := &vaultcommon.GetSecretsRequest{}
	err := request.Payload.UnmarshalTo(r)
	if err != nil {
		return capabilities.CapabilityResponse{}, getSecretsUserError(fmt.Errorf("could not unmarshal payload to GetSecretsRequest: %w", err))
	}

	err = s.ValidateGetSecretsRequest(ctx, r)
	if err != nil {
		return capabilities.CapabilityResponse{}, getSecretsUserError(fmt.Errorf("could not validate get secrets request: %w", err))
	}

	for idx, req := range r.Requests {
		if req == nil { // defensive: protobuf strips nil elements, but guard against in-process callers
			s.lggr.Errorw("get secrets request contains nil secret request", "index", idx)
			return capabilities.CapabilityResponse{}, getSecretsUserError(fmt.Errorf("nil secret request at index %d", idx))
		}
		if req.Id != nil && vaultutils.NormalizeOwner(req.Id.Owner) != vaultutils.NormalizeOwner(request.Metadata.WorkflowOwner) {
			s.lggr.Errorw("get secrets request owner mismatch", "index", idx, "secretOwner", req.Id.Owner, "workflowOwner", request.Metadata.WorkflowOwner)
			return capabilities.CapabilityResponse{}, getSecretsUserError(fmt.Errorf("secret identifier owner %q does not match workflow owner %q at index %d", req.Id.Owner, request.Metadata.WorkflowOwner, idx))
		}
	}

	md := request.Metadata
	id := vaultcommon.BuildWorkflowGetSecretsRequestID(md)
	s.lggr.Debugw("received workflow get secrets request", "requestID", id, "request", r.String())

	if r.GetSecretsDirectly {
		respPB, derr := s.handleGetSecretsDirect(ctx, id, r)
		if derr != nil {
			return capabilities.CapabilityResponse{}, derr
		}
		return toCapabilityResponse(respPB)
	}

	resp, err := s.handleRequest(ctx, vaulttypes.MethodSecretsGet, id, r)
	if err != nil {
		return capabilities.CapabilityResponse{}, err
	}

	// Note: we can drop the signatures from the response above here
	// since only a valid report will be successfully decryptable by the workflow DON.
	respPB := &vaultcommon.GetSecretsResponse{}
	err = proto.Unmarshal(resp.Payload, respPB)
	if err != nil {
		return capabilities.CapabilityResponse{}, fmt.Errorf("could not unmarshal response to GetSecretsResponse: %w", err)
	}

	return toCapabilityResponse(respPB)
}

func toCapabilityResponse(respPB *vaultcommon.GetSecretsResponse) (capabilities.CapabilityResponse, error) {
	anyProto, err := anypb.New(respPB)
	if err != nil {
		return capabilities.CapabilityResponse{}, fmt.Errorf("could not marshal response to anypb: %w", err)
	}

	return capabilities.CapabilityResponse{
		Payload: anyProto,
	}, nil
}

func (s *Capability) CreateSecrets(ctx context.Context, request *vaultcommon.CreateSecretsRequest) (*vaulttypes.Response, error) {
	s.lggr.Debugw("received create secrets request", "requestID", request.RequestId, "request", request.String())
	if err := validateEncryptedSecretsUniformOwners(request.EncryptedSecrets); err != nil {
		return nil, err
	}
	err := s.ValidateCreateSecretsRequest(ctx, s.publicKey.Get(), request, false)
	if err != nil {
		s.lggr.Debugw("failed validation checks", "requestID", request.RequestId, "err", err)
		return nil, err
	}
	return s.handleRequest(ctx, vaulttypes.MethodSecretsCreate, request.RequestId, request)
}

func (s *Capability) UpdateSecrets(ctx context.Context, request *vaultcommon.UpdateSecretsRequest) (*vaulttypes.Response, error) {
	s.lggr.Debugw("received update secrets request", "requestID", request.RequestId, "request", request.String())
	if err := validateEncryptedSecretsUniformOwners(request.EncryptedSecrets); err != nil {
		return nil, err
	}
	err := s.ValidateUpdateSecretsRequest(ctx, s.publicKey.Get(), request, false)
	if err != nil {
		s.lggr.Debugw("failed validation checks", "requestID", request.RequestId, "err", err)
		return nil, err
	}
	return s.handleRequest(ctx, vaulttypes.MethodSecretsUpdate, request.RequestId, request)
}

func (s *Capability) DeleteSecrets(ctx context.Context, request *vaultcommon.DeleteSecretsRequest) (*vaulttypes.Response, error) {
	s.lggr.Debugw("received delete secrets request", "requestID", request.RequestId, "request", request.String())
	err := s.ValidateDeleteSecretsRequest(ctx, request)
	if err != nil {
		s.lggr.Debugw("failed validation checks", "requestID", request.RequestId, "request", request.String(), "err", err)
		return nil, err
	}
	if err := validateSecretIdentifiersUniformOwners(request.Ids); err != nil {
		s.lggr.Debugw("failed uniform owner checks", "requestID", request.RequestId, "request", request.String(), "err", err)
		return nil, err
	}
	return s.handleRequest(ctx, vaulttypes.MethodSecretsDelete, request.RequestId, request)
}

func (s *Capability) GetSecrets(ctx context.Context, requestID string, request *vaultcommon.GetSecretsRequest) (*vaulttypes.Response, error) {
	s.lggr.Debugw("received get secrets request", "requestID", requestID, "request", request.String())
	if err := s.ValidateGetSecretsRequest(ctx, request); err != nil {
		s.lggr.Debugw("failed validation checks", "requestID", requestID, "request", request.String(), "err", err)
		return nil, getSecretsUserError(err)
	}

	// No auth needed, as this method is not exposed externally
	return s.handleRequest(ctx, vaulttypes.MethodSecretsGet, requestID, request)
}

func (s *Capability) ListSecretIdentifiers(ctx context.Context, request *vaultcommon.ListSecretIdentifiersRequest) (*vaulttypes.Response, error) {
	s.lggr.Debugw("received list secret identifiers request", "requestID", request.RequestId, "request", request.String())
	err := s.ValidateListSecretIdentifiersRequest(ctx, request)
	if err != nil {
		s.lggr.Debugw("failed validation checks", "requestID", request.RequestId, "request", request.String(), "err", err)
		return nil, err
	}
	return s.handleRequest(ctx, vaulttypes.MethodSecretsList, request.RequestId, request)
}

func (s *Capability) GetPublicKey(ctx context.Context, request *vaultcommon.GetPublicKeyRequest) (*vaultcommon.GetPublicKeyResponse, error) {
	l := logger.With(s.lggr, "method", "GetPublicKey")
	l.Debug("received get public key request")

	pubKey := s.publicKey.Get()
	if pubKey == nil {
		l.Debug("could not get public key: is the plugin initialized?")
		return nil, errors.New("could not get public key: is the plugin initialized?")
	}

	pkb, err := pubKey.Marshal()
	if err != nil {
		l.Debugw("could not marshal public key", "err", err)
		return nil, fmt.Errorf("could not marshal public key: %w", err)
	}

	// When the encrypt-only gate is open, return only the stable sub-key
	// (Group/G_bar/H, without HArray) so consumers that only encrypt (e.g. the CRE
	// CLI) are unaffected by DKG reshares that redistribute HArray.
	open, err := s.encryptOnlyEnabled.IsOpen(ctx)
	if err != nil {
		return nil, fmt.Errorf("could not evaluate encrypt-only gate: %w", err)
	}
	if open {
		l.Debug("encrypt-only gate open: stripping HArray, returning encrypt-only public key")
		pkb, err = encryptOnlyPublicKey(pkb)
		if err != nil {
			l.Debugw("could not derive encrypt-only public key", "err", err)
			return nil, fmt.Errorf("could not derive encrypt-only public key: %w", err)
		}
	}

	return &vaultcommon.GetPublicKeyResponse{
		PublicKey: hex.EncodeToString(pkb),
	}, nil
}

// encryptOnlyPublicKey takes the marshaled TDH2 vault public key JSON
// ({Group, G_bar, H, HArray}) and returns the same JSON with HArray removed.
// HArray holds the per-recipient verification shares, which are redistributed
// (and so change) on every DKG reshare; Group/G_bar/H are the stable parts
// required to encrypt. Encrypt-only consumers use the result so they are
// unaffected by reshares.
func encryptOnlyPublicKey(pkJSON []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(pkJSON, &m); err != nil {
		return nil, fmt.Errorf("failed to unmarshal public key json: %w", err)
	}
	delete(m, "HArray")
	out, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal encrypt-only public key json: %w", err)
	}
	return out, nil
}

func validateEncryptedSecretsUniformOwners(encryptedSecrets []*vaultcommon.EncryptedSecret) error {
	var owner string
	for idx, enc := range encryptedSecrets {
		if enc == nil || enc.Id == nil {
			continue
		}
		if owner == "" {
			owner = enc.Id.Owner
			continue
		}
		if vaultutils.NormalizeOwner(enc.Id.Owner) != vaultutils.NormalizeOwner(owner) {
			return fmt.Errorf("encrypted secret owner at index %d %q does not match batch owner %q", idx, enc.Id.Owner, owner)
		}
	}
	return nil
}

func validateSecretIdentifiersUniformOwners(ids []*vaultcommon.SecretIdentifier) error {
	var owner string
	for idx, id := range ids {
		if id == nil {
			continue
		}
		if owner == "" {
			owner = id.Owner
			continue
		}
		if vaultutils.NormalizeOwner(id.Owner) != vaultutils.NormalizeOwner(owner) {
			return fmt.Errorf("secret identifier owner at index %d %q does not match batch owner %q", idx, id.Owner, owner)
		}
	}
	return nil
}

// handleRequest queues request for the OCR plugin and waits for its response.
// method is the vault JSON-RPC method name (vaulttypes.MethodSecrets*), used to
// label the requests-received metric.
func (s *Capability) handleRequest(ctx context.Context, method, requestID string, request proto.Message) (*vaulttypes.Response, error) {
	s.lifecycle.RecordReceived(ctx, requestID, method, s.clock.Now())
	respCh := make(chan *vaulttypes.Response, 1)
	s.handler.SendRequest(ctx, &vaulttypes.Request{
		Payload:      request,
		ResponseChan: respCh,

		ExpiryTimeVal: s.clock.Now().Add(s.expiresAfter),
		IDVal:         requestID,
	})
	s.lggr.Debugw("sent request to OCR handler", "requestID", requestID)
	select {
	case <-ctx.Done():
		s.lggr.Debugw("request timed out", "requestID", requestID, "error", ctx.Err())
		s.lifecycle.FinalizeTimeout(ctx, requestID)
		return nil, ctx.Err()
	case resp := <-respCh:
		s.lggr.Debugw("received response for request", "requestID", requestID, "error", resp.Error)
		respAt := s.clock.Now()
		if resp.Error != "" {
			s.lifecycle.FinalizeResponseError(ctx, requestID, respAt, resp.Error)
			return nil, fmt.Errorf("error processing request %s: %w", requestID, errors.New(resp.Error))
		}

		s.lifecycle.FinalizeSuccess(ctx, requestID, respAt)
		return resp, nil
	}
}

func NewCapability(
	lggr logger.Logger,
	clock clockwork.Clock,
	expiresAfter time.Duration,
	handler *requests.Handler[*vaulttypes.Request, *vaulttypes.Response],
	capabilitiesRegistry registry.CapabilitiesRegistry,
	publicKey *LazyPublicKey,
	directReader *LazyDirectSecretsReader,
	limitsFactory limits.Factory,
	lifecycle *RequestLifecycleTracker,
) (*Capability, error) {
	if lifecycle == nil {
		return nil, errors.New("vault capability requires a non-nil request lifecycle tracker")
	}
	requestValidator, err := NewRequestValidatorFromLimitsFactory(limitsFactory)
	if err != nil {
		return nil, err
	}
	zoneBRestrictor, err := newZoneBRestrictor(lggr, limitsFactory, capabilitiesRegistry)
	if err != nil {
		return nil, err
	}
	if zoneBRestrictor == nil {
		return nil, errors.New("vault capability requires a non-nil zone-b restrictor")
	}
	if directReader == nil {
		return nil, errors.New("vault capability requires a non-nil direct secrets reader")
	}
	encryptOnlyEnabled, err := limits.MakeGateLimiter(limitsFactory, cresettings.Default.VaultPublicKeyEncryptOnlyEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to create vault public key encrypt-only gate limiter: %w", err)
	}
	if encryptOnlyEnabled == nil {
		return nil, errors.New("vault capability requires a non-nil encrypt-only gate limiter")
	}
	return &Capability{
		lggr:                 logger.Named(lggr, "VaultCapability"),
		clock:                clock,
		expiresAfter:         expiresAfter,
		handler:              handler,
		capabilitiesRegistry: capabilitiesRegistry,
		publicKey:            publicKey,
		lifecycle:            lifecycle,
		zoneBRestrictor:      zoneBRestrictor,
		directReader:         directReader,
		encryptOnlyEnabled:   encryptOnlyEnabled,
		RequestValidator:     requestValidator,
	}, nil
}
