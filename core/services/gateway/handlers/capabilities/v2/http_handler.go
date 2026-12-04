package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	gateway_common "github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/api"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/handlers"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/handlers/capabilities/v2/metrics"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/network"
)

var _ handlers.Handler = (*gatewayHandler)(nil)

const (
	handlerName                          = "HTTPCapabilityHandler"
	defaultCleanUpPeriodMs               = 1000 * 60 * 10 // 10 minutes
	defaultMaxTriggerRequestDurationMs   = 1000 * 60      // 1 minute
	defaultNodeSendTimeoutMs             = 1000 * 10      // 10 seconds
	defaultInitialIntervalMs             = 100
	defaultMaxIntervalTimeMs             = 1000 * 30 // 30 seconds
	defaultMultiplier                    = 2.0
	defaultMetadataPullIntervalMs        = 1000 * 60 // 1 minute
	defaultMetadataAggregationIntervalMs = 1000 * 60 // 1 minute
	defaultMetadataPullRequestTimeoutMs  = 1000 * 30 // 30 seconds
	internalErrorMessage                 = "Internal server error occurred while processing the request"
	defaultOutboundRequestCacheTTLMs     = 1000 * 60 * 10      // 10 minutes
	defaultJWTReplayPeriodMs             = 1000 * 60 * 60 * 24 // 24 hours
	defaultSendResponseTimeoutMs         = 1000 * 5            // 5 seconds
)

type gatewayHandler struct {
	services.StateMachine
	config            ServiceConfig
	shards            []*handlers.ShardEndpoint          // all DON shards served by this handler, across the full DON×shard matrix
	nodeAddrToShard   map[string]*handlers.ShardEndpoint // node address -> owning shard, for routing responses back to the correct shard conn manager
	lggr              logger.Logger
	httpClient        network.HTTPClient
	wg                sync.WaitGroup
	stopCh            services.StopChan
	responseCache     ResponseCache // Caches HTTP responses to avoid redundant requests for outbound HTTP actions
	triggerHandler    HTTPTriggerHandler
	metadataHandler   *WorkflowMetadataHandler // Handles authorization for HTTP trigger requests
	metrics           *metrics.Metrics
	httpClientFactory network.HTTPClientFactory

	// Limiters. "Node" throughout means a workflow DON node calling this gateway.
	globalNodeRateLimiter      limits.RateLimiter                         // Rate across all incoming node requests
	perNodeRateLimiters        map[string]limits.RateLimiter              // Rate per node, one independent bucket per DON member
	mtlsRequestRateLimiter     limits.RateLimiter                         // Rate across outbound mTLS requests
	mtlsConcurrencyLimiter     limits.ResourcePoolLimiter[int]            // In-flight outbound mTLS requests
	outboundConcurrencyLimiter limits.ResourcePoolLimiter[int]            // In-flight outbound HTTP action requests across all nodes
	perNodeOutboundLimiters    map[string]limits.ResourcePoolLimiter[int] // Same, per node, so one node cannot take every slot
	responseSizeLimiter        limits.BoundLimiter[commonconfig.Size]     // Response body read per outbound HTTP action, whatever the node asks for
	responseCacheLimiters      responseCacheLimiters                      // Entry count, entry size and total size of responseCache
}

type ResponseCache interface {
	// Set caches a response if it is cacheable (2xx or 4xx status codes) and the cache is empty or expired for the given request.
	Set(ctx context.Context, req gateway_common.OutboundHTTPRequest, response gateway_common.OutboundHTTPResponse)

	// Fetch retrieves a response from the cache if it exists and the age of cached response is less than the max age of the request.
	// If the cached response is expired or not cached, it fetches a new response from the fetchFn.
	// The response is cached if it is cacheable and storeOnFetch is true.
	Fetch(ctx context.Context, req gateway_common.OutboundHTTPRequest, fetchFn func() gateway_common.OutboundHTTPResponse, storeOnFetch bool) gateway_common.OutboundHTTPResponse

	// DeleteExpired removes all cached responses that have exceeded their TTL (Time To Live).
	DeleteExpired(ctx context.Context) int
}

type ServiceConfig struct {
	// MaxTriggerRequestDurationMs is the maximum time allowed for each trigger broadcast request to a workflow node
	MaxTriggerRequestDurationMs int `json:"maxTriggerRequestDurationMs"`

	// NodeSendTimeoutMs bounds each individual send attempt to a single workflow node. It must be smaller
	// than MaxTriggerRequestDurationMs so that one slow/unresponsive node cannot delay sending to the rest
	// of the DON; the send is retried on the next attempt if it times out.
	NodeSendTimeoutMs int `json:"nodeSendTimeoutMs"`

	// RetryConfig defines retry behavior for trigger broadcast requests to workflow nodes
	RetryConfig RetryConfig `json:"retryConfig"`

	// CleanUpPeriodMs is the interval for cleaning up expired HTTP action cache entries, HTTP trigger request callbacks and stale workflow metadata data
	CleanUpPeriodMs int `json:"cleanUpPeriodMs"`

	// MetadataPullIntervalMs is how often to poll workflow nodes for metadata updates
	MetadataPullIntervalMs int `json:"metadataPullIntervalMs"`

	// MetadataAggregationIntervalMs is how often to sync local workflow metadata state with recent metadata updates
	MetadataAggregationIntervalMs int `json:"metadataAggregationIntervalMs"`

	// MetadataPullRequestTimeoutMs is the timeout for metadata pull requests to workflow nodes
	MetadataPullRequestTimeoutMs int `json:"metadataPullRequestTimeoutMs"`

	// OutboundRequestCacheTTLMs is how long to cache outbound HTTP action responses from external endpoints before they expire
	OutboundRequestCacheTTLMs int `json:"outboundRequestCacheTTLMs"`

	// JWTReplayPeriodMs is how long JWT IDs are cached to prevent replay attacks (in milliseconds)
	JWTReplayPeriodMs int `json:"jwtReplayPeriodMs"`
}

type RetryConfig struct {
	// InitialIntervalMs is the starting delay between retry attempts
	InitialIntervalMs int `json:"initialIntervalMs"`

	// MaxIntervalTimeMs is the maximum delay between retry attempts
	MaxIntervalTimeMs int `json:"maxIntervalTimeMs"`

	// Multiplier is the factor by which the retry interval increases after each failed attempt
	Multiplier float64 `json:"multiplier"`
}

func NewGatewayHandler(handlerConfig json.RawMessage, dons *handlers.ShardedDONs, httpClient network.HTTPClient, lggr logger.Logger, lf limits.Factory, httpClientFactory network.HTTPClientFactory, orgResolver orgresolver.OrgResolver) (*gatewayHandler, error) {
	var cfg ServiceConfig
	err := json.Unmarshal(handlerConfig, &cfg)
	if err != nil {
		return nil, err
	}
	cfg = WithDefaults(cfg)

	shards, nodeAddrToShard, err := dons.BuildShardEndpoints()
	if err != nil {
		return nil, fmt.Errorf("failed to build shard endpoints: %w", err)
	}
	members := handlers.AllMembers(shards)

	globalNodeRateLimiter, err := lf.MakeRateLimiter(cresettings.Default.GatewayHTTPGlobalRate)
	if err != nil {
		return nil, fmt.Errorf("failed to create global node rate limiter: %w", err)
	}
	perNodeRateLimiters := make(map[string]limits.RateLimiter, len(members))
	for _, member := range members {
		var rl limits.RateLimiter
		rl, err = lf.MakeRateLimiter(cresettings.Default.GatewayHTTPPerNodeRate)
		if err != nil {
			return nil, fmt.Errorf("failed to create per-node rate limiter for %s: %w", member.Address, err)
		}
		perNodeRateLimiters[member.Address] = rl
	}

	userRateLimiter, err := lf.MakeRateLimiter(cresettings.Default.PerWorkflow.HTTPTrigger.RateLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create user rate limiter: %w", err)
	}

	mtlsRequestRateLimiter, err := lf.MakeRateLimiter(cresettings.Default.GatewayHTTPActionMtlsRequestRate)
	if err != nil {
		return nil, fmt.Errorf("failed to create mtls rate limiter: %w", err)
	}

	mtlsConcurrencyLimiter, err := limits.MakeResourcePoolLimiter(lf, cresettings.Default.GatewayHTTPActionMtlsConcurrencyLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create mtls concurrency limiter: %w", err)
	}

	outboundConcurrencyLimiter, err := limits.MakeResourcePoolLimiter(lf, cresettings.Default.GatewayHTTPActionOutboundConcurrencyLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create outbound concurrency limiter: %w", err)
	}
	perNodeOutboundLimiters := make(map[string]limits.ResourcePoolLimiter[int], len(members))
	for _, member := range members {
		var pl limits.ResourcePoolLimiter[int]
		pl, err = limits.MakeResourcePoolLimiter(lf, cresettings.Default.GatewayHTTPActionOutboundPerNodeConcurrencyLimit)
		if err != nil {
			return nil, fmt.Errorf("failed to create per-node outbound concurrency limiter for %s: %w", member.Address, err)
		}
		perNodeOutboundLimiters[member.Address] = pl
	}

	responseSizeLimiter, err := limits.MakeUpperBoundLimiter(lf, cresettings.Default.GatewayHTTPActionResponseSizeLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create response size limiter: %w", err)
	}
	cacheLimiters, err := newResponseCacheLimiters(lf)
	if err != nil {
		return nil, fmt.Errorf("failed to create response cache limiters: %w", err)
	}

	metrics, err := metrics.NewMetrics(members)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize metrics: %w", err)
	}

	metadataHandler := NewWorkflowMetadataHandler(lggr, cfg, shards, nodeAddrToShard, metrics)
	triggerHandler := NewHTTPTriggerHandler(lggr, cfg, shards, nodeAddrToShard, metadataHandler, userRateLimiter, metrics, orgResolver)
	return &gatewayHandler{
		config:                 cfg,
		shards:                 shards,
		nodeAddrToShard:        nodeAddrToShard,
		lggr:                   logger.Named(lggr, handlerName),
		httpClient:             httpClient,
		globalNodeRateLimiter:  globalNodeRateLimiter,
		perNodeRateLimiters:    perNodeRateLimiters,
		mtlsRequestRateLimiter: mtlsRequestRateLimiter,
		mtlsConcurrencyLimiter: mtlsConcurrencyLimiter,

		outboundConcurrencyLimiter: outboundConcurrencyLimiter,
		perNodeOutboundLimiters:    perNodeOutboundLimiters,
		responseSizeLimiter:        responseSizeLimiter,
		responseCacheLimiters:      cacheLimiters,

		stopCh:            make(services.StopChan),
		responseCache:     newResponseCache(lggr, cfg.OutboundRequestCacheTTLMs, cacheLimiters, metrics),
		triggerHandler:    triggerHandler,
		metadataHandler:   metadataHandler,
		metrics:           metrics,
		httpClientFactory: httpClientFactory,
	}, nil
}

func WithDefaults(cfg ServiceConfig) ServiceConfig {
	if cfg.CleanUpPeriodMs == 0 {
		cfg.CleanUpPeriodMs = defaultCleanUpPeriodMs
	}
	if cfg.MaxTriggerRequestDurationMs == 0 {
		cfg.MaxTriggerRequestDurationMs = defaultMaxTriggerRequestDurationMs
	}
	if cfg.NodeSendTimeoutMs == 0 {
		cfg.NodeSendTimeoutMs = defaultNodeSendTimeoutMs
	}
	if cfg.NodeSendTimeoutMs > cfg.MaxTriggerRequestDurationMs {
		cfg.NodeSendTimeoutMs = cfg.MaxTriggerRequestDurationMs
	}
	if cfg.MetadataPullIntervalMs == 0 {
		cfg.MetadataPullIntervalMs = defaultMetadataPullIntervalMs
	}
	if cfg.MetadataAggregationIntervalMs == 0 {
		cfg.MetadataAggregationIntervalMs = defaultMetadataAggregationIntervalMs
	}
	if cfg.MetadataPullRequestTimeoutMs == 0 {
		cfg.MetadataPullRequestTimeoutMs = defaultMetadataPullRequestTimeoutMs
	}
	if cfg.RetryConfig.InitialIntervalMs == 0 {
		cfg.RetryConfig.InitialIntervalMs = defaultInitialIntervalMs
	}
	if cfg.RetryConfig.MaxIntervalTimeMs == 0 {
		cfg.RetryConfig.MaxIntervalTimeMs = defaultMaxIntervalTimeMs
	}
	if cfg.RetryConfig.Multiplier == 0 {
		cfg.RetryConfig.Multiplier = defaultMultiplier
	}
	if cfg.OutboundRequestCacheTTLMs == 0 {
		cfg.OutboundRequestCacheTTLMs = defaultOutboundRequestCacheTTLMs
	}
	if cfg.JWTReplayPeriodMs == 0 {
		cfg.JWTReplayPeriodMs = defaultJWTReplayPeriodMs
	}
	return cfg
}

// outboundResponseMaxBytes returns the response body limit to apply to req: the node's requested
// maxBytes, capped at GatewayHTTPActionResponseSizeLimit. A request without maxBytes gets the cap
// rather than the shared HTTP client's default, which is sized for other handlers.
func (h *gatewayHandler) outboundResponseMaxBytes(ctx context.Context, req gateway_common.OutboundHTTPRequest) uint32 {
	defaultLimit := cresettings.Default.GatewayHTTPActionResponseSizeLimit.DefaultValue
	limit := limitOrDefault(ctx, h.lggr, h.responseSizeLimiter, defaultLimit)
	if limit <= 0 {
		h.lggr.Errorw("Non-positive response size limit, using its default", "limit", limit, "default", defaultLimit)
		limit = defaultLimit
	}
	ceiling := uint32(min(int64(limit), math.MaxUint32)) //nolint:gosec // G115: clamped to the uint32 range above
	if req.MaxResponseBytes == 0 || req.MaxResponseBytes > ceiling {
		return ceiling
	}
	return req.MaxResponseBytes
}

func (h *gatewayHandler) Methods() []string {
	return []string{
		gateway_common.MethodWorkflowExecute,
		gateway_common.MethodHTTPAction,
		gateway_common.MethodPushWorkflowMetadata,
		gateway_common.MethodPullWorkflowMetadata,
	}
}

func (h *gatewayHandler) HandleNodeMessage(ctx context.Context, resp *jsonrpc.Response[json.RawMessage], nodeAddr string) error {
	if resp.ID == "" {
		return fmt.Errorf("received response with empty request ID from node %s", nodeAddr)
	}
	h.lggr.Debugw("handling incoming node message", "requestID", resp.ID, "nodeAddr", nodeAddr)
	nodeRateLimiter, ok := h.perNodeRateLimiters[nodeAddr]
	if !ok {
		return fmt.Errorf("received message from unexpected node %s", nodeAddr)
	}
	if !nodeRateLimiter.Allow(ctx) {
		h.metrics.IncrementCapabilityNodeThrottled(ctx, nodeAddr, h.lggr)
		return fmt.Errorf("rate limit exceeded for node %s", nodeAddr)
	}
	if !h.globalNodeRateLimiter.Allow(ctx) {
		h.metrics.IncrementGlobalThrottled(ctx, h.lggr)
		return errors.New("global rate limit exceeded")
	}
	// Node messages follow the format "<methodName>/<workflowID>/<uuid>" or
	// "<methodName>/<workflowID>/<workflowExecutionID>/<uuid>". Messages are routed
	// based on the method in the ID.
	// Any messages without "/" is assumed to be a trigger response to a prior user request.
	if strings.Contains(resp.ID, "/") {
		if resp.Result == nil {
			h.lggr.Errorw("received response with empty result from node", "nodeAddr", nodeAddr, "error", resp.Error)
			return fmt.Errorf("received response with empty result from node %s", nodeAddr)
		}
		parts := strings.Split(resp.ID, "/")
		methodName := parts[0]
		switch methodName {
		case gateway_common.MethodHTTPAction:
			h.metrics.IncrementActionRequestCount(ctx, nodeAddr, h.lggr)
			err := h.makeOutgoingRequest(ctx, resp, nodeAddr)
			if err != nil {
				h.metrics.IncrementActionRequestFailures(ctx, nodeAddr, h.lggr)
			}
			return err
		case gateway_common.MethodPushWorkflowMetadata:
			h.metrics.IncrementMetadataRequestCount(ctx, nodeAddr, gateway_common.MethodPushWorkflowMetadata, h.lggr)
			err := h.metadataHandler.OnMetadataPush(ctx, resp, nodeAddr)
			if err != nil {
				h.metrics.IncrementMetadataProcessingFailures(ctx, nodeAddr, gateway_common.MethodPushWorkflowMetadata, h.lggr)
			}
			return err
		case gateway_common.MethodPullWorkflowMetadata:
			h.metrics.IncrementMetadataRequestCount(ctx, nodeAddr, gateway_common.MethodPullWorkflowMetadata, h.lggr)
			err := h.metadataHandler.OnMetadataPullResponse(ctx, resp, nodeAddr)
			if err != nil {
				h.metrics.IncrementMetadataProcessingFailures(ctx, nodeAddr, gateway_common.MethodPullWorkflowMetadata, h.lggr)
			}
			return err
		default:
			return fmt.Errorf("unsupported method %s in node message ID %s", methodName, resp.ID)
		}
	}
	return h.triggerHandler.HandleNodeTriggerResponse(ctx, resp, nodeAddr)
}

func (h *gatewayHandler) send(ctx context.Context, httpReq network.HTTPRequest, req gateway_common.OutboundHTTPRequest) (*network.HTTPResponse, error) {
	if req.Mtls == nil {
		return h.httpClient.Send(ctx, httpReq)
	}

	if h.httpClientFactory == nil {
		return nil, errors.New("nil http client factory, cannot make mtls request")
	}

	// Instantiate a throwaway HTTP client with the provided Mtls client certificate provided.
	// We do this to ensure that we don't accidentally leak auth'd connections to other users.
	// Note: this isn't a DOS vector because
	// a) we have a global rate limit above which limits abuse
	// b) we apply rate limits limiting the ability of sending nodes to spam requests
	// c) we apply per-owner rate limits in the action capability in the
	// workflow node limiting the ability of users to abuse this flow by spamming Mtls requests.
	// The client enforces the mtls concurrency limit internally (on the request's
	// capped-timeout context) before delegating to the underlying transport.
	client, err := h.httpClientFactory(network.HTTPClientConfig{
		Mtls: &gateway_common.MtlsAuth{
			PrivateKey:  req.Mtls.PrivateKey,
			Certificate: req.Mtls.Certificate,
		},
		ConcurrencyLimiter: h.mtlsConcurrencyLimiter,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate http client for mtls request: %w", err)
	}

	// We don't have access to the org here, so this will fall back to the environment default (=false).
	// That's appropriate because all fields set on the request come from untrusted nodes.
	// The capability separately applies an org-specific check.

	// Note: we intentionally consume the rate-limit after instantiating the client so that a malicious user
	// can't send requests with invalid mtls credentials and thus cheaply consume global tokens.
	if !h.mtlsRequestRateLimiter.Allow(ctx) {
		return nil, fmt.Errorf("global mtls request rate limit exceeded: %w", network.ErrBlockedRequest)
	}

	return client.Send(ctx, httpReq)
}

// createHTTPRequestCallback creates a callback function that makes the actual HTTP request
func (h *gatewayHandler) createHTTPRequestCallback(ctx context.Context, requestID string, httpReq network.HTTPRequest, req gateway_common.OutboundHTTPRequest, nodeAddr string) func() gateway_common.OutboundHTTPResponse {
	return func() gateway_common.OutboundHTTPResponse {
		l := logger.With(h.lggr, "requestID", requestID, "method", req.Method, "timeout", req.TimeoutMs)
		numHeaders := len(httpReq.MultiHeaders)
		if numHeaders == 0 {
			numHeaders = len(httpReq.Headers) //nolint:staticcheck // SA1019: legacy requests carry deprecated Headers when MultiHeaders is not set
		}
		l.Debugw("Sending request to client", "requestBodySize", len(httpReq.Body), "numHeaders", numHeaders)
		start := time.Now()
		resp, err := h.send(ctx, httpReq, req)
		externalEndpointLatency := time.Since(start)
		// Record the actual outbound-call duration for both success and failure.
		// Cache hits never invoke this callback, so they emit no observation here.
		h.metrics.RecordCustomerEndpointRequestLatency(ctx, nodeAddr, externalEndpointLatency.Milliseconds(), h.lggr)
		if err != nil {
			isBlockedRequest := errors.Is(err, network.ErrBlockedRequest)
			isHTTPSendError := errors.Is(err, network.ErrHTTPSend)
			isHTTPReadError := errors.Is(err, network.ErrHTTPRead)
			isExternalEndpointError := isHTTPSendError || isHTTPReadError

			switch {
			case isBlockedRequest:
				l.Warnw("HTTP request blocked", "requestID", requestID, "err", err)
				h.metrics.IncrementBlockedRequestCount(ctx, h.lggr)
			case isHTTPSendError:
				l.Warnw("error while sending HTTP request to external endpoint", "requestID", requestID, "err", err)
				h.metrics.IncrementHTTPSendErrorCount(ctx, h.lggr)
			case isHTTPReadError:
				l.Warnw("error while reading HTTP response from external endpoint", "requestID", requestID, "err", err)
				h.metrics.IncrementHTTPReadErrorCount(ctx, h.lggr)
			default:
				l.Errorw("error while sending HTTP request", "requestID", requestID, "err", err)
			}

			return gateway_common.OutboundHTTPResponse{
				ErrorMessage:            err.Error(),
				IsExternalEndpointError: isExternalEndpointError, // error while sending request to or reading response from external endpoint
				IsValidationError:       isBlockedRequest,        // validation error before sending request to external endpoint
				ExternalEndpointLatency: externalEndpointLatency,
			}
		}
		numHeaders = len(resp.MultiHeaders)
		if numHeaders == 0 {
			numHeaders = len(resp.Headers) //nolint:staticcheck // SA1019: legacy responses carry deprecated Headers when MultiHeaders is not set
		}
		l.Debugw("Received HTTP response", "responseBodySize", len(resp.Body), "statusCode", resp.StatusCode, "numHeaders", numHeaders)
		h.metrics.IncrementCustomerEndpointResponseCount(ctx, strconv.Itoa(resp.StatusCode), h.lggr)
		return gateway_common.OutboundHTTPResponse{
			StatusCode:              resp.StatusCode,
			Headers:                 resp.Headers, //nolint:staticcheck // Headers is deprecated in OutboundHTTPResponse, but populated for backwards compatibility
			MultiHeaders:            resp.MultiHeaders,
			Body:                    resp.Body,
			ExternalEndpointLatency: externalEndpointLatency,
		}
	}
}

func (h *gatewayHandler) HandleLegacyUserMessage(context.Context, *api.Message, handlers.Callback) error {
	return errors.New("HTTP capability gateway handler does not support legacy messages")
}

func (h *gatewayHandler) HandleJSONRPCUserMessage(ctx context.Context, req jsonrpc.Request[json.RawMessage], callback handlers.Callback) error {
	h.metrics.IncrementTriggerRequestCount(ctx, h.lggr)
	err := h.triggerHandler.HandleUserTriggerRequest(ctx, &req, callback, time.Now())
	if err != nil {
		h.lggr.Errorw("failed to handle user trigger request", "requestID",
			req.ID, "err", err)
		// error response is sent to the response channel by the trigger handler
		// so return nil after logging
	}
	return nil
}

func (h *gatewayHandler) makeOutgoingRequest(ctx context.Context, resp *jsonrpc.Response[json.RawMessage], nodeAddr string) error {
	requestID := resp.ID
	h.lggr.Debugw("handling outgoing message", "requestID", requestID, "nodeAddr", nodeAddr)
	var req gateway_common.OutboundHTTPRequest
	err := json.Unmarshal(*resp.Result, &req)
	if err != nil {
		return fmt.Errorf("failed to unmarshal HTTP request from node %s: %w", nodeAddr, err)
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	httpReq := network.HTTPRequest{
		Method:           req.Method,
		URL:              req.URL,
		Headers:          req.Headers, //nolint:staticcheck // forward deprecated Headers for backward compatibility; request uses MultiHeaders when set
		MultiHeaders:     req.MultiHeaders,
		Body:             req.Body,
		MaxResponseBytes: h.outboundResponseMaxBytes(ctx, req),
		Timeout:          timeout,
	}

	sendResponseTimeout := time.Duration(defaultSendResponseTimeoutMs) * time.Millisecond

	// Reserve a slot before dispatching, so a rejected request never buffers a response. The rejection is logged, not sent to the node
	release, err := h.acquireOutboundSlot(ctx, nodeAddr)
	if err != nil {
		return err
	}

	// send response to node async
	h.wg.Go(func() {
		// not cancelled when parent is cancelled to ensure the goroutine can finish
		baseCtx := context.WithoutCancel(ctx)
		defer release(baseCtx)
		httpCtx, httpCancel := context.WithTimeout(baseCtx, timeout)
		defer httpCancel()
		l := logger.With(h.lggr, "requestID", requestID, "method", req.Method, "timeout", req.TimeoutMs)
		var outboundResp gateway_common.OutboundHTTPResponse
		// The gateway-side request timer starts here, immediately before the
		// callback is created: it covers cache/HTTP processing plus the response
		// send for each admitted request. Parsing, admission, and goroutine
		// scheduling happen earlier and are intentionally excluded. Requests
		// rejected synchronously (before this goroutine runs) are represented by
		// the failure counters, not by request-duration samples.
		requestStart := time.Now()
		callback := h.createHTTPRequestCallback(httpCtx, requestID, httpReq, req, nodeAddr)
		if req.CacheSettings.MaxAgeMs > 0 {
			h.metrics.IncrementCacheReadCount(ctx, h.lggr)
			outboundResp = h.responseCache.Fetch(httpCtx, req, callback, req.CacheSettings.Store)
		} else {
			outboundResp = callback()
			if req.CacheSettings.Store {
				h.responseCache.Set(httpCtx, req, outboundResp)
			}
		}
		h.metrics.IncrementActionCapabilityRequestCount(ctx, nodeAddr, h.lggr)
		// Use a separate context for sending the response to the node so that an
		// expired HTTP request timeout does not prevent delivering the result.
		sendCtx, sendCancel := context.WithTimeout(baseCtx, sendResponseTimeout)
		defer sendCancel()
		sendStart := time.Now()
		err := h.sendResponseToNode(sendCtx, requestID, outboundResp, nodeAddr)
		h.metrics.RecordActionResponseSendLatency(ctx, nodeAddr, time.Since(sendStart).Milliseconds(), h.lggr)
		h.metrics.RecordActionRequestLatency(ctx, nodeAddr, time.Since(requestStart).Milliseconds(), h.lggr)
		if err != nil {
			l.Errorw("error sending response to node", "err", err, "nodeAddr", nodeAddr, "requestID", requestID)
			h.metrics.IncrementActionCapabilityFailures(ctx, nodeAddr, h.lggr)
		}
	})
	return nil
}

// acquireOutboundSlot reserves a slot against the global and per-node bounds, rolling back the
// global one if the per-node bound rejects. Non-blocking; release MUST be called exactly once.
func (h *gatewayHandler) acquireOutboundSlot(ctx context.Context, nodeAddr string) (release func(context.Context), err error) {
	perNode, ok := h.perNodeOutboundLimiters[nodeAddr]
	if !ok {
		return nil, fmt.Errorf("received outbound request from unexpected node %s", nodeAddr)
	}

	if err = h.outboundConcurrencyLimiter.Use(ctx, 1); err != nil {
		h.metrics.IncrementOutboundConcurrencyThrottled(ctx, nodeAddr, metrics.BoundGlobal, h.lggr)
		return nil, fmt.Errorf("gateway outbound concurrency limit reached: %w", err)
	}
	if err = perNode.Use(ctx, 1); err != nil {
		if freeErr := h.outboundConcurrencyLimiter.Free(ctx, 1); freeErr != nil {
			h.lggr.Errorw("failed to release global outbound slot after per-node rejection", "err", freeErr, "nodeAddr", nodeAddr)
		}
		h.metrics.IncrementOutboundConcurrencyThrottled(ctx, nodeAddr, metrics.BoundPerWorkflowNode, h.lggr)
		return nil, fmt.Errorf("outbound concurrency limit reached for node %s: %w", nodeAddr, err)
	}

	return func(releaseCtx context.Context) {
		if freeErr := perNode.Free(releaseCtx, 1); freeErr != nil {
			h.lggr.Errorw("failed to release per-node outbound slot", "err", freeErr, "nodeAddr", nodeAddr)
		}
		if freeErr := h.outboundConcurrencyLimiter.Free(releaseCtx, 1); freeErr != nil {
			h.lggr.Errorw("failed to release global outbound slot", "err", freeErr, "nodeAddr", nodeAddr)
		}
	}, nil
}

func (h *gatewayHandler) HealthReport() map[string]error {
	return map[string]error{handlerName: h.Healthy()}
}

func (h *gatewayHandler) Name() string {
	return handlerName
}

func (h *gatewayHandler) Start(ctx context.Context) error {
	return h.StartOnce(handlerName, func() error {
		h.lggr.Info("Starting " + handlerName)
		err := h.triggerHandler.Start(ctx)
		if err != nil {
			return fmt.Errorf("failed to start HTTP trigger handler: %w", err)
		}
		err = h.metadataHandler.Start(ctx)
		if err != nil {
			return fmt.Errorf("failed to start HTTP auth handler: %w", err)
		}
		h.wg.Go(func() {
			ticker := time.NewTicker(time.Duration(h.config.CleanUpPeriodMs) * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					h.responseCache.DeleteExpired(ctx)
				case <-h.stopCh:
					return
				}
			}
		})
		return nil
	})
}

func (h *gatewayHandler) Close() error {
	return h.StopOnce(handlerName, func() error {
		h.lggr.Info("Closing " + handlerName)
		err := h.triggerHandler.Close()
		if err != nil {
			h.lggr.Errorw("failed to close HTTP trigger handler", "err", err)
		}
		err = h.metadataHandler.Close()
		if err != nil {
			h.lggr.Errorw("failed to close HTTP auth handler", "err", err)
		}
		if err = h.globalNodeRateLimiter.Close(); err != nil {
			h.lggr.Errorw("failed to close global node rate limiter", "err", err)
		}
		for nodeAddr, rl := range h.perNodeRateLimiters {
			if err = rl.Close(); err != nil {
				h.lggr.Errorw("failed to close per-node rate limiter", "nodeAddr", nodeAddr, "err", err)
			}
		}
		if err = h.mtlsRequestRateLimiter.Close(); err != nil {
			h.lggr.Errorw("failed to close mtls request rate limiter", "err", err)
		}
		if err = h.mtlsConcurrencyLimiter.Close(); err != nil {
			h.lggr.Errorw("failed to close mtls concurrency limiter", "err", err)
		}
		if err = h.outboundConcurrencyLimiter.Close(); err != nil {
			h.lggr.Errorw("failed to close outbound concurrency limiter", "err", err)
		}
		for nodeAddr, pl := range h.perNodeOutboundLimiters {
			if err = pl.Close(); err != nil {
				h.lggr.Errorw("failed to close per-node outbound concurrency limiter", "nodeAddr", nodeAddr, "err", err)
			}
		}
		close(h.stopCh)
		h.wg.Wait()
		// Closed after in-flight requests finish, since they read these limits.
		if err = h.responseSizeLimiter.Close(); err != nil {
			h.lggr.Errorw("failed to close response size limiter", "err", err)
		}
		if err = h.responseCacheLimiters.Close(); err != nil {
			h.lggr.Errorw("failed to close response cache limiters", "err", err)
		}
		return nil
	})
}

func (h *gatewayHandler) sendResponseToNode(ctx context.Context, requestID string, resp gateway_common.OutboundHTTPResponse, nodeAddr string) error {
	params, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	rawParams := json.RawMessage(params)
	req := &jsonrpc.Request[json.RawMessage]{
		Version: jsonrpc.JsonRpcVersion,
		ID:      requestID,
		Method:  gateway_common.MethodHTTPAction,
		Params:  &rawParams,
	}

	shard, ok := h.nodeAddrToShard[nodeAddr]
	if !ok {
		return fmt.Errorf("cannot route response to unknown node %s (no owning shard)", nodeAddr)
	}
	err = shard.ConnMgr.SendToNode(ctx, nodeAddr, req)
	if err != nil {
		return err
	}

	h.lggr.Debugw("sent response to node", "to", nodeAddr, "shard", shard.DonID)
	return nil
}
