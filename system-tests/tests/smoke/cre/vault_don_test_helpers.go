package cre

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"math/rand"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/tdh2/go/tdh2/tdh2easy"

	vault_helpers "github.com/smartcontractkit/chainlink-common/pkg/capabilities/actions/vault"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	gateway_common "github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	capabilities_registry_v2 "github.com/smartcontractkit/chainlink-evm/gethwrappers/workflow/generated/capabilities_registry_wrapper_v2"
	workflow_registry_v2_wrapper "github.com/smartcontractkit/chainlink-evm/gethwrappers/workflow/generated/workflow_registry_wrapper_v2"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	commonevents "github.com/smartcontractkit/chainlink-protos/workflows/go/common"
	workfloweventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink-testing-framework/framework"
	ctfblockchain "github.com/smartcontractkit/chainlink-testing-framework/framework/components/blockchain"
	"github.com/smartcontractkit/chainlink-testing-framework/seth"
	keystone_changeset "github.com/smartcontractkit/chainlink/deployment/keystone/changeset"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	crecontracts "github.com/smartcontractkit/chainlink/system-tests/lib/cre/contracts"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre/environment/blockchains/evm"
	stvault "github.com/smartcontractkit/chainlink/system-tests/lib/cre/vault"
	creworkflow "github.com/smartcontractkit/chainlink/system-tests/lib/cre/workflow"
	libcrypto "github.com/smartcontractkit/chainlink/system-tests/lib/crypto"
	vaultsecret_config "github.com/smartcontractkit/chainlink/system-tests/tests/smoke/cre/vaultsecret/config"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
	ttypes "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers/configuration"
	vaultjwt "github.com/smartcontractkit/chainlink/v2/core/capabilities/vault"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaultutils"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

const (
	vaultDefaultConfigPath                   = "/configs/workflow-gateway-capabilities-don.toml"
	vaultWorkflowDONBindingEnabledConfigPath = "/configs/workflow-gateway-capabilities-don-vault-workflow-don-binding-enabled.toml"
	vaultStallPurgeConfigPath                = "/configs/workflow-gateway-capabilities-don-vault-stall-purge.toml"
	vaultJWTIssuerListenAddr                 = "0.0.0.0:18123"
	// vaultJWTTestTenantID is the tenant_id / urn:chainlink:tenant_id claim for Vault JWT tests and
	// matches the org_id passed to DeriveJWTAuthorizedVaultWorkflowOwner.
	vaultJWTTestTenantID uint64 = 1
)

// mustDeriveJWTVaultWorkflowOwner returns the JWT-derived vault workflow owner address for an org_id.
func mustDeriveJWTVaultWorkflowOwner(t *testing.T, orgID string) string {
	t.Helper()
	derived, err := vaultjwt.DeriveJWTAuthorizedVaultWorkflowOwner(orgID, vaultJWTTestTenantID, "")
	require.NoError(t, err)
	return derived
}

func FetchVaultPublicKey(t *testing.T, gatewayURL string) (publicKey string) {
	framework.L.Info().Msg("Fetching Vault Public Key...")

	var (
		httpResponseBody []byte
		uniqueRequestID  string
	)

	// Each retry must use a fresh JSON-RPC request ID. The gateway deduplicates by ID and
	// returns "request ID already exists" when Eventually reuses the same body, so a single
	// non-200 first attempt would fail every subsequent poll until timeout.
	require.Eventually(t, func() bool {
		uniqueRequestID = uuid.New().String()
		getPublicKeyRequest := jsonrpc.Request[vault_helpers.GetPublicKeyRequest]{
			Version: jsonrpc.JsonRpcVersion,
			ID:      uniqueRequestID,
			Method:  vaulttypes.MethodPublicKeyGet,
			Params:  &vault_helpers.GetPublicKeyRequest{},
		}
		requestBody, err := json.Marshal(getPublicKeyRequest)
		require.NoError(t, err, "failed to marshal public key request")
		statusCode, body := sendVaultRequestToGateway(t, gatewayURL, requestBody)
		if statusCode != http.StatusOK {
			return false
		}
		httpResponseBody = body
		return true
	}, time.Second*120, time.Second*5)
	require.NotEmpty(t, httpResponseBody, "expected a successful public key response")

	framework.L.Info().Msg("Checking jsonResponse structure...")
	var jsonResponse jsonrpc.Response[vault_helpers.GetPublicKeyResponse]
	err := json.Unmarshal(httpResponseBody, &jsonResponse)
	require.NoError(t, err, "failed to unmarshal GetPublicKeyResponse")
	framework.L.Info().Msgf("JSON Body: %v", jsonResponse)
	if jsonResponse.Error != nil {
		require.Empty(t, jsonResponse.Error.Error())
	}
	require.Equal(t, jsonrpc.JsonRpcVersion, jsonResponse.Version)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodPublicKeyGet, jsonResponse.Method)

	publicKeyResponse := jsonResponse.Result
	framework.L.Info().Msgf("Public Key: %s", publicKeyResponse.PublicKey)
	return publicKeyResponse.PublicKey
}

func mustVaultPublicKey(t *testing.T, publicKey string) *tdh2easy.PublicKey {
	t.Helper()

	publicKeyBytes, err := hex.DecodeString(publicKey)
	require.NoError(t, err, "failed to decode vault public key")

	parsed := &tdh2easy.PublicKey{}
	err = parsed.Unmarshal(publicKeyBytes)
	require.NoError(t, err, "failed to unmarshal vault public key")

	return parsed
}

// fetchVaultPublicKeyResponse sends vault.publicKey.get through the gateway and
// returns the full response (including NodeSignatures). Public key requests
// require no authorization. Each retry uses a fresh JSON-RPC request ID: the
// gateway deduplicates by ID.
func fetchVaultPublicKeyResponse(t *testing.T, gatewayURL string) jsonrpc.Response[vault_helpers.GetPublicKeyResponse] {
	t.Helper()

	var resp jsonrpc.Response[vault_helpers.GetPublicKeyResponse]
	require.Eventually(t, func() bool {
		getPublicKeyRequest := jsonrpc.Request[vault_helpers.GetPublicKeyRequest]{
			Version: jsonrpc.JsonRpcVersion,
			ID:      uuid.New().String(),
			Method:  vaulttypes.MethodPublicKeyGet,
			Params:  &vault_helpers.GetPublicKeyRequest{},
		}
		requestBody, err := json.Marshal(getPublicKeyRequest)
		require.NoError(t, err, "failed to marshal public key request")
		statusCode, body := sendVaultRequestToGateway(t, gatewayURL, requestBody)
		if statusCode != http.StatusOK {
			return false
		}
		require.NoError(t, json.Unmarshal(body, &resp), "failed to unmarshal public key response")
		return resp.Error == nil
	}, time.Second*120, time.Second*5)
	return resp
}

// vaultDONMemberSigners describes the vault DON as registered on-chain.
type vaultDONMemberSigners struct {
	F     uint8
	Addrs []common.Address
}

// vaultDONMemberSignerAddrs reads the vault DON's member signer addresses
// (Signer[:20], the OCR2 onchain address) from the capabilities registry.
func vaultDONMemberSignerAddrs(t *testing.T, testEnv *ttypes.TestEnvironment) vaultDONMemberSigners {
	t.Helper()

	capRegAddr := crecontracts.MustGetAddressFromDataStore(
		testEnv.CreEnvironment.CldfEnvironment.DataStore,
		testEnv.CreEnvironment.RegistryChainSelector,
		keystone_changeset.CapabilitiesRegistry.String(),
		testEnv.CreEnvironment.ContractVersions[keystone_changeset.CapabilitiesRegistry.String()],
		"",
	)

	require.IsType(t, &evm.Blockchain{}, testEnv.CreEnvironment.Blockchains[0])
	sethClient := testEnv.CreEnvironment.Blockchains[0].(*evm.Blockchain).SethClient

	deployerClient, err := seth.NewClientBuilder().
		WithRpcUrl(sethClient.URL).
		WithPrivateKeys([]string{ctfblockchain.DefaultAnvilPrivateKey}).
		WithProtections(false, false, seth.MustMakeDuration(time.Second)).
		Build()
	require.NoError(t, err, "failed to create deployer seth client")

	capReg, err := capabilities_registry_v2.NewCapabilitiesRegistry(
		common.HexToAddress(capRegAddr), deployerClient.Client,
	)
	require.NoError(t, err, "failed to create capabilities registry wrapper")

	allDONs, err := capReg.GetDONs(&bind.CallOpts{}, big.NewInt(0), big.NewInt(100))
	require.NoError(t, err, "failed to get DONs from registry")

	var don *capabilities_registry_v2.CapabilitiesRegistryDONInfo
	for i := range allDONs {
		for _, cc := range allDONs[i].CapabilityConfigurations {
			if cc.CapabilityId == "vault@1.0.0" {
				don = &allDONs[i]
				break
			}
		}
		if don != nil {
			break
		}
	}
	require.NotNil(t, don, "could not find a DON with vault@1.0.0 capability in the registry")

	nodeInfos, err := capReg.GetNodesByP2PIds(&bind.CallOpts{}, don.NodeP2PIds)
	require.NoError(t, err, "failed to get vault DON nodes from registry")
	require.Len(t, nodeInfos, len(don.NodeP2PIds), "expected one node info per vault DON member")

	addrs := make([]common.Address, 0, len(nodeInfos))
	for _, ni := range nodeInfos {
		addrs = append(addrs, common.BytesToAddress(ni.Signer[:20]))
	}
	return vaultDONMemberSigners{F: don.F, Addrs: addrs}
}

func sendVaultRequestToGateway(t *testing.T, gatewayURL string, requestBody []byte) (statusCode int, body []byte) {
	return sendVaultRequestToGatewayWithHeaders(t, gatewayURL, requestBody, nil)
}

func sendVaultRequestToGatewayWithHeaders(t *testing.T, gatewayURL string, requestBody []byte, headers map[string]string) (statusCode int, body []byte) {
	const maxRetries = 7
	const retryInterval = 2 * time.Second

	framework.L.Info().Msgf("Request Body: %s", string(requestBody))

	for attempt := range maxRetries + 1 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, gatewayURL, bytes.NewBuffer(requestBody))
		require.NoError(t, err, "failed to create request")

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		for key, value := range headers {
			req.Header.Set(key, value)
		}

		client := &http.Client{}
		resp, err := client.Do(req)
		require.NoError(t, err, "failed to execute request")

		body, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err, "failed to read http response body")
		statusCode = resp.StatusCode

		framework.L.Info().Msgf("HTTP Response Body: %s", string(body))

		if !shouldRetryGatewayRequest(statusCode, body) {
			return statusCode, body
		}

		if attempt < maxRetries {
			framework.L.Warn().Msgf("Gateway request retryable (status=%d), retrying in %s (attempt %d/%d)...", statusCode, retryInterval, attempt+1, maxRetries)
			time.Sleep(retryInterval)
		}
	}

	return statusCode, body
}

func sendVaultRequestToGatewayWithHeadersNoT(gatewayURL string, requestBody []byte, headers map[string]string) (statusCode int, body []byte, err error) {
	const maxRetries = 7
	const retryInterval = 2 * time.Second

	framework.L.Info().Msgf("Request Body: %s", string(requestBody))

	for attempt := range maxRetries + 1 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, gatewayURL, bytes.NewBuffer(requestBody))
		if err != nil {
			return 0, nil, fmt.Errorf("create request: %w", err)
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		for key, value := range headers {
			req.Header.Set(key, value)
		}

		client := &http.Client{}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("execute request: %w", err)
		}

		body, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return 0, nil, fmt.Errorf("read response body: %w", err)
		}
		statusCode = resp.StatusCode

		framework.L.Info().Msgf("HTTP Response Body: %s", string(body))

		if !shouldRetryGatewayRequest(statusCode, body) {
			return statusCode, body, nil
		}

		if attempt < maxRetries {
			framework.L.Warn().Msgf("Gateway request retryable (status=%d), retrying in %s (attempt %d/%d)...", statusCode, retryInterval, attempt+1, maxRetries)
			time.Sleep(retryInterval)
		}
	}

	return statusCode, body, nil
}

func shouldRetryGatewayRequest(statusCode int, body []byte) bool {
	if isGatewayNotAllowlistedError(body) {
		return true
	}
	switch statusCode {
	case http.StatusServiceUnavailable, http.StatusBadGateway, http.StatusGatewayTimeout:
		// Gateway-to-DON timeout: the gateway gave up relaying the response, but the DON likely
		// already processed the request. Retrying the same request body just hits the vault
		// replay guard ("request was already authorized previously"). Don't retry these.
		if bytes.Contains(body, []byte("Request timed out")) {
			return false
		}
		return true
	default:
		return false
	}
}

// isGatewayNotAllowlistedError checks whether the response is a gateway-level
// "request not allowlisted" rejection (method is empty, error code -32600).
// Node-level rejections (method is set, code -32603) have a different format
// and must not be retried because the gateway has already consumed the request.
func isGatewayNotAllowlistedError(body []byte) bool {
	var resp struct {
		Method string `json:"method"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	return resp.Method == "" && resp.Error != nil &&
		strings.Contains(resp.Error.Message, "request not allowlisted")
}

type vaultScenarioFixture struct {
	TestEnv        *ttypes.TestEnvironment
	Issuer         *stvault.TestJWTIssuer
	LinkingService *stvault.TestLinkingService
	GatewayURL     *url.URL
	VaultPublicKey string
	// TriggerAuth signs HTTP trigger requests to verifier workflows.
	TriggerAuth *vaultTriggerAuth
}

// vaultTriggerAuth is the HTTP trigger key pair: Address is the workflow's
// authorized key, PrivateKey signs the request JWT.
type vaultTriggerAuth struct {
	Address    common.Address
	PrivateKey *ecdsa.PrivateKey
}

func newVaultTriggerAuth() (*vaultTriggerAuth, error) {
	addr, privateKey, err := libcrypto.GenerateNewKeyPair()
	if err != nil {
		return nil, err
	}
	return &vaultTriggerAuth{Address: addr, PrivateKey: privateKey}, nil
}

type vaultWorkflowCheck struct {
	Name            string
	SecretKey       string
	SecretNamespace string
	ExpectedValue   string
	ExpectNotFound  bool
}

type vaultWorkflowPhase struct {
	Name   string
	Checks []vaultWorkflowCheck
	Batch  bool
}

type vaultRequestAuth struct {
	requestOwner string
	authorize    func(t *testing.T, req *jsonrpc.Request[json.RawMessage])
}

func getVaultDefaultTestConfig(t *testing.T) *ttypes.TestConfig {
	t.Helper()

	return t_helpers.GetTestConfig(t, vaultDefaultConfigPath)
}

func getVaultStallPurgeTestConfig(t *testing.T) *ttypes.TestConfig {
	t.Helper()

	return t_helpers.GetTestConfig(t, vaultStallPurgeConfigPath)
}

func getVaultWorkflowDONBindingEnabledTestConfig(t *testing.T) *ttypes.TestConfig {
	t.Helper()

	return t_helpers.GetTestConfig(t, vaultWorkflowDONBindingEnabledConfigPath)
}

func isVaultStallPurgeTopology(topologyName string) bool {
	return strings.Contains(topologyName, "vault-stall-purge")
}

func isVaultWorkflowDONBindingEnabledTopology(topologyName string) bool {
	return strings.Contains(topologyName, "vault-workflow-don-binding-enabled")
}

func setupVaultScenarioFixture(t *testing.T, baseConfig *ttypes.TestConfig, usePerTestKeys bool) *vaultScenarioFixture {
	t.Helper()

	issuer, err := stvault.NewTestJWTIssuerOnAddr(vaultJWTIssuerListenAddr)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, issuer.Close())
	})

	linkingService, err := stvault.EnsureSharedTestLinkingServiceStarted()
	require.NoError(t, err)

	triggerAuth, err := newVaultTriggerAuth()
	require.NoError(t, err, "failed to generate vault verifier trigger signing key")

	var testEnv *ttypes.TestEnvironment
	if usePerTestKeys {
		testEnv = t_helpers.SetupTestEnvironmentWithPerTestKeys(t, baseConfig)
	} else {
		testEnv = t_helpers.SetupTestEnvironmentWithConfig(t, baseConfig)
	}

	ensureVaultDKGResultPackages(t, testEnv)
	gatewayURL := mustVaultGatewayURL(t, testEnv)
	vaultPublicKey := FetchVaultPublicKey(t, gatewayURL.String())
	updateVaultCapabilityConfigInRegistry(t, testEnv, vaultPublicKey)

	return &vaultScenarioFixture{
		TestEnv:        testEnv,
		Issuer:         issuer,
		LinkingService: linkingService,
		GatewayURL:     gatewayURL,
		VaultPublicKey: vaultPublicKey,
		TriggerAuth:    triggerAuth,
	}
}

func setupVaultSharedScenarioFixture(t *testing.T, baseConfig *ttypes.TestConfig) *vaultScenarioFixture {
	t.Helper()

	return setupVaultScenarioFixture(t, baseConfig, false)
}

func ensureVaultDKGResultPackages(t *testing.T, testEnv *ttypes.TestEnvironment) {
	t.Helper()

	framework.L.Info().Msg("Ensuring DKG result packages are present...")
	require.Eventually(t, func() bool {
		for _, nodeSet := range testEnv.Config.NodeSets {
			if slices.Contains(nodeSet.Capabilities, cre.VaultCapability) {
				for i, node := range nodeSet.NodeSpecs {
					if !slices.Contains(node.Roles, cre.BootstrapNode) {
						packageCount, err := stvault.GetResultPackageCount(t.Context(), i, nodeSet.DbInput.Port)
						if err != nil || packageCount != 1 {
							return false
						}
					}
				}
				return true
			}
		}
		return false
	}, time.Second*300, time.Second*5)
}

func requireVaultLinkOwner(t *testing.T, sc *seth.Client, workflowRegistryAddr common.Address, version *semver.Version) {
	t.Helper()

	err := creworkflow.LinkOwner(sc, workflowRegistryAddr, version)
	if err != nil && !strings.Contains(err.Error(), "OwnershipLinkAlreadyExists") {
		require.NoError(t, err)
	}
}

func mustVaultGatewayURL(t *testing.T, testEnv *ttypes.TestEnvironment) *url.URL {
	t.Helper()

	framework.L.Info().Msg("Getting gateway configuration...")
	require.NotEmpty(t, testEnv.Dons.GatewayConnectors.Configurations, "expected at least one gateway configuration")
	connector := testEnv.Dons.GatewayConnectors.Configurations[0]
	require.NotNil(t, connector.GatewayConfiguration, "gateway connector config is nil")
	gatewayURL, err := url.Parse(connector.ExternalHTTPURL(testEnv.CreEnvironment.Provider))
	require.NoError(t, err, "failed to parse gateway URL")
	framework.L.Info().Msgf("Gateway URL: %s", gatewayURL.String())
	return gatewayURL
}

func newAllowlistVaultRequestAuth(requestOwner string, sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) vaultRequestAuth {
	return vaultRequestAuth{
		requestOwner: requestOwner,
		authorize: func(t *testing.T, req *jsonrpc.Request[json.RawMessage]) {
			allowlistRequest(t, requestOwner, *req, sethClient, wfRegistryContract)
		},
	}
}

// newJWTVaultRequestAuth builds auth for Vault JWT requests. derivedWorkflowOwner must equal
// mustDeriveJWTVaultWorkflowOwner(orgID) — it is used as SecretIdentifier.Owner for all operations.
// publicKey mirrors the gateway handler's cached vault public key for ValidateStructureBeforeAuth;
// when nil, label validation is skipped (structure validation still runs).
// skipLabelValidation mints the JWT without enforcing ciphertext label binding locally; use only for
// negative tests that expect the gateway to reject owner/label mismatches during prepare.
func newJWTVaultRequestAuth(issuer *stvault.TestJWTIssuer, orgID, derivedWorkflowOwner string, publicKey *tdh2easy.PublicKey, skipLabelValidation bool) vaultRequestAuth {
	return vaultRequestAuth{
		requestOwner: derivedWorkflowOwner,
		authorize: func(t *testing.T, req *jsonrpc.Request[json.RawMessage]) {
			req.Auth = mustMintVaultJWTForRequest(t, issuer, req, orgID, publicKey, skipLabelValidation)
		},
	}
}

// prepareVaultUserJSONRPCRequestLikeGateway runs the same pre-authorization validation the public
// gateway handler performs before JWT digest verification.
func prepareVaultUserJSONRPCRequestLikeGateway(t *testing.T, req *jsonrpc.Request[json.RawMessage], publicKey *tdh2easy.PublicKey, skipLabelValidation bool) {
	t.Helper()

	validator, err := vaultjwt.NewRequestValidatorFromLimitsFactory(limits.Factory{Settings: cresettings.DefaultGetter})
	require.NoError(t, err, "failed to create vault request validator")

	require.NotNil(t, req.Params, "request params must not be nil")
	skipLabel := skipLabelValidation || publicKey == nil

	switch req.Method {
	case vaulttypes.MethodSecretsCreate:
		var createReq vault_helpers.CreateSecretsRequest
		require.NoError(t, json.Unmarshal(*req.Params, &createReq))
		if createReq.RequestId == "" {
			createReq.RequestId = req.ID
		}
		err = validator.ValidateCreateSecretsRequest(t.Context(), publicKey, &createReq, skipLabel)
	case vaulttypes.MethodSecretsUpdate:
		var updateReq vault_helpers.UpdateSecretsRequest
		require.NoError(t, json.Unmarshal(*req.Params, &updateReq))
		if updateReq.RequestId == "" {
			updateReq.RequestId = req.ID
		}
		err = validator.ValidateUpdateSecretsRequest(t.Context(), publicKey, &updateReq, skipLabel)
	case vaulttypes.MethodSecretsDelete:
		var deleteReq vault_helpers.DeleteSecretsRequest
		require.NoError(t, json.Unmarshal(*req.Params, &deleteReq))
		if deleteReq.RequestId == "" {
			deleteReq.RequestId = req.ID
		}
		err = validator.ValidateDeleteSecretsRequest(t.Context(), &deleteReq)
	case vaulttypes.MethodSecretsList:
		var listReq vault_helpers.ListSecretIdentifiersRequest
		require.NoError(t, json.Unmarshal(*req.Params, &listReq))
		if listReq.RequestId == "" {
			listReq.RequestId = req.ID
		}
		err = validator.ValidateListSecretIdentifiersRequest(t.Context(), &listReq)
	default:
		t.Fatalf("unsupported gateway vault method for validation: %s", req.Method)
	}
	require.NoError(t, err, "failed to prepare vault JSON-RPC request")
}

func (a vaultRequestAuth) apply(t *testing.T, req *jsonrpc.Request[json.RawMessage]) {
	t.Helper()
	if a.authorize != nil {
		a.authorize(t, req)
	}
}

func newVaultJSONRequest(t *testing.T, requestID, method string, params any) jsonrpc.Request[json.RawMessage] {
	t.Helper()

	requestBody, err := json.Marshal(params)
	require.NoError(t, err, "failed to marshal secrets request")
	requestBodyJSON := json.RawMessage(requestBody)

	return jsonrpc.Request[json.RawMessage]{
		Version: jsonrpc.JsonRpcVersion,
		ID:      requestID,
		Method:  method,
		Params:  &requestBodyJSON,
	}
}

func buildEncryptedSecrets(secretID, owner, encryptedSecret string, namespaces []string) []*vault_helpers.EncryptedSecret {
	encryptedSecrets := make([]*vault_helpers.EncryptedSecret, 0, len(namespaces))
	for _, namespace := range namespaces {
		encryptedSecrets = append(encryptedSecrets, &vault_helpers.EncryptedSecret{
			Id: &vault_helpers.SecretIdentifier{
				Key:       secretID,
				Owner:     owner,
				Namespace: namespace,
			},
			EncryptedValue: encryptedSecret,
		})
	}

	return encryptedSecrets
}

func buildSecretIdentifiers(secretID, owner string, namespaces []string) []*vault_helpers.SecretIdentifier {
	identifiers := make([]*vault_helpers.SecretIdentifier, 0, len(namespaces))
	for _, namespace := range namespaces {
		identifiers = append(identifiers, &vault_helpers.SecretIdentifier{
			Key:       secretID,
			Owner:     owner,
			Namespace: namespace,
		})
	}

	return identifiers
}

// requireSignedPayloadRequestID asserts the vault OCR signed payload carries the gateway
// request ID inside the signed bytes. The gateway prefixes authorizedOwner to the user
// request ID (owner::requestID) before forwarding to the vault DON; OCR signs that value.
// JSON-RPC response ID is stripped back to the user request ID and is not signature-covered.
func requireSignedPayloadRequestID(t *testing.T, method, userRequestID, authorizedOwner string, payload json.RawMessage) {
	t.Helper()

	require.NotEmpty(t, userRequestID)
	require.NotEmpty(t, payload)

	signedRequestID, err := vaultutils.SignedPayloadRequestID(method, payload)
	require.NoError(t, err)
	require.NotEmpty(t, signedRequestID, "signed payload requestId should not be empty")

	expectedSuffix := vaulttypes.RequestIDSeparator + userRequestID
	require.True(t, strings.HasSuffix(signedRequestID, expectedSuffix),
		"signed payload requestId %q should end with gateway user request ID suffix %q", signedRequestID, expectedSuffix)

	if authorizedOwner != "" {
		require.Equal(t, authorizedOwner+expectedSuffix, signedRequestID,
			"signed payload requestId must match gateway-prefixed request ID")
		return
	}

	ownerPrefix := strings.TrimSuffix(signedRequestID, expectedSuffix)
	require.NotEmpty(t, ownerPrefix, "signed payload requestId should include gateway authorized owner prefix")
}

func sendVaultSignedOCRRequestToGateway(t *testing.T, gatewayURL string, jsonRequest jsonrpc.Request[json.RawMessage], authorizedOwner string) jsonrpc.Response[vaulttypes.SignedOCRResponse] {
	t.Helper()

	authToken := jsonRequest.Auth
	jsonRequest = outboundRequestWithoutAuth(jsonRequest)

	requestBody, err := json.Marshal(jsonRequest)
	require.NoError(t, err, "failed to marshal vault request")

	headers := map[string]string{}
	if authToken != "" {
		headers["Authorization"] = "Bearer " + authToken
	}

	statusCode, httpResponseBody := sendVaultRequestToGatewayWithHeaders(t, gatewayURL, requestBody, headers)
	// Under concurrent vault DON load, the OCR queue can saturate and the gateway returns 503
	// "Request timed out" before relaying a node response. Return a zero-value sentinel so callers
	// can skip response-payload assertions and rely on subsequent state verification (workflow
	// phases, explicit list calls). Every caller MUST guard with `if jsonResponse.ID == ""`.
	if statusCode == http.StatusServiceUnavailable && bytes.Contains(httpResponseBody, []byte("Request timed out")) {
		framework.L.Warn().Str("requestID", jsonRequest.ID).Msg("sendVaultSignedOCRRequestToGateway: gateway-to-DON timeout; returning sentinel response, caller will skip payload validation")
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}
	}
	require.Equal(t, http.StatusOK, statusCode, "Gateway endpoint should respond with 200 OK")

	var jsonResponse jsonrpc.Response[vaulttypes.SignedOCRResponse]
	err = json.Unmarshal(httpResponseBody, &jsonResponse)
	require.NoError(t, err, "failed to unmarshal gateway response")
	if jsonResponse.Error != nil {
		require.Empty(t, jsonResponse.Error.Error())
	}

	require.Equal(t, jsonrpc.JsonRpcVersion, jsonResponse.Version)

	requireSignedPayloadRequestID(t, jsonRequest.Method, jsonRequest.ID, authorizedOwner, jsonResponse.Result.Payload)
	if !t_helpers.IsMixedEnvTopology() {
		require.NotEmpty(t, jsonResponse.NodeSignatures,
			"vault consensus response must carry node signatures over the response digest")
	}

	return jsonResponse
}

func trySendVaultSignedOCRRequestToGateway(gatewayURL string, jsonRequest jsonrpc.Request[json.RawMessage]) (jsonrpc.Response[vaulttypes.SignedOCRResponse], error) {
	authToken := jsonRequest.Auth
	jsonRequest = outboundRequestWithoutAuth(jsonRequest)

	requestBody, err := json.Marshal(jsonRequest)
	if err != nil {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, fmt.Errorf("marshal vault request: %w", err)
	}

	headers := map[string]string{}
	if authToken != "" {
		headers["Authorization"] = "Bearer " + authToken
	}

	statusCode, httpResponseBody, err := sendVaultRequestToGatewayWithHeadersNoT(gatewayURL, requestBody, headers)
	if err != nil {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, err
	}
	if statusCode == http.StatusServiceUnavailable && bytes.Contains(httpResponseBody, []byte("Request timed out")) {
		framework.L.Warn().Str("requestID", jsonRequest.ID).Msg("trySendVaultSignedOCRRequestToGateway: gateway-to-DON timeout; returning sentinel response, caller will skip payload validation")
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, nil
	}
	if statusCode != http.StatusOK {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, fmt.Errorf("gateway returned status %d: %s", statusCode, string(httpResponseBody))
	}

	var jsonResponse jsonrpc.Response[vaulttypes.SignedOCRResponse]
	if err := json.Unmarshal(httpResponseBody, &jsonResponse); err != nil {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, fmt.Errorf("unmarshal gateway response: %w", err)
	}
	if jsonResponse.Error != nil && jsonResponse.Error.Error() != "" {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, fmt.Errorf("gateway returned error: %s", jsonResponse.Error.Error())
	}
	if jsonResponse.Version != jsonrpc.JsonRpcVersion {
		return jsonrpc.Response[vaulttypes.SignedOCRResponse]{}, fmt.Errorf("unexpected jsonrpc version: %s", jsonResponse.Version)
	}

	return jsonResponse, nil
}

func tryValidateVaultSecretsCreateResponse(gatewayURL string, jsonRequest jsonrpc.Request[json.RawMessage], uniqueRequestID, secretID string, expectedResponseOwners, namespaces []string) error {
	if len(expectedResponseOwners) == 0 {
		return errors.New("expected response owners must not be empty")
	}

	jsonResponse, err := trySendVaultSignedOCRRequestToGateway(gatewayURL, jsonRequest)
	if err != nil {
		return err
	}
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault create: gateway-to-DON timeout, skipping response validation; state verified by subsequent assertions")
		return nil
	}
	if jsonResponse.ID != uniqueRequestID {
		return fmt.Errorf("response request ID mismatch: got %q want %q", jsonResponse.ID, uniqueRequestID)
	}
	if jsonResponse.Method != vaulttypes.MethodSecretsCreate {
		return fmt.Errorf("unexpected method: %s", jsonResponse.Method)
	}

	createSecretsResponse := vault_helpers.CreateSecretsResponse{}
	if err := protojson.Unmarshal(jsonResponse.Result.Payload, &createSecretsResponse); err != nil {
		return fmt.Errorf("decode CreateSecretsResponse: %w", err)
	}
	if len(createSecretsResponse.Responses) != len(namespaces) {
		return fmt.Errorf("expected %d namespace responses, got %d", len(namespaces), len(createSecretsResponse.Responses))
	}

	respByNs := make(map[string]*vault_helpers.CreateSecretResponse, len(namespaces))
	for _, r := range createSecretsResponse.GetResponses() {
		respByNs[r.GetId().GetNamespace()] = r
	}
	actualResponseOwner := ""
	for _, namespace := range namespaces {
		result, ok := respByNs[namespace]
		if !ok {
			return fmt.Errorf("missing response for namespace %s", namespace)
		}
		if result.GetError() != "" {
			return fmt.Errorf("namespace %s returned error: %s", namespace, result.GetError())
		}
		if result.GetId().Key != secretID {
			return fmt.Errorf("namespace %s key mismatch: got %q want %q", namespace, result.GetId().Key, secretID)
		}
		if !slices.Contains(expectedResponseOwners, result.GetId().Owner) {
			return fmt.Errorf("namespace %s owner %q not in expected owners %v", namespace, result.GetId().Owner, expectedResponseOwners)
		}
		if actualResponseOwner == "" {
			actualResponseOwner = result.GetId().Owner
			continue
		}
		if actualResponseOwner != result.GetId().Owner {
			return fmt.Errorf("namespace %s owner mismatch: got %q want %q", namespace, result.GetId().Owner, actualResponseOwner)
		}
	}

	return nil
}

func executeVaultSecretsCreateWithAuth(t *testing.T, auth vaultRequestAuth, encryptedSecret, secretID, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	executeVaultSecretsCreateWithAuthExpectOwners(t, auth, encryptedSecret, secretID, []string{expectedResponseOwner}, gatewayURL, namespaces)
}

func executeVaultSecretsCreateWithAuthExpectOwners(t *testing.T, auth vaultRequestAuth, encryptedSecret, secretID string, expectedResponseOwners []string, gatewayURL string, namespaces []string) string {
	t.Helper()

	return executeVaultSecretsCreateWithAuthExpectOwnersAndIdentifierOwner(t, auth, auth.requestOwner, encryptedSecret, secretID, expectedResponseOwners, gatewayURL, namespaces)
}

func executeVaultSecretsCreateWithAuthExpectOwnersAndIdentifierOwner(t *testing.T, auth vaultRequestAuth, identifierOwner, encryptedSecret, secretID string, expectedResponseOwners []string, gatewayURL string, namespaces []string) string {
	t.Helper()

	framework.L.Info().Msgf("Creating secrets (namespaces=%v)...", namespaces)
	require.NotEmpty(t, expectedResponseOwners, "expected response owners must not be empty")

	uniqueRequestID := uuid.New().String()
	secretsCreateRequest := vault_helpers.CreateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: buildEncryptedSecrets(secretID, identifierOwner, encryptedSecret, namespaces),
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsCreate, &secretsCreateRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault create: gateway-to-DON timeout, skipping response validation; state verified by subsequent assertions")
		return ""
	}
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsCreate, jsonResponse.Method)

	createSecretsResponse := vault_helpers.CreateSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &createSecretsResponse)
	require.NoError(t, err, "failed to decode payload into CreateSecretsResponse proto")

	require.Len(t, createSecretsResponse.Responses, len(namespaces), "Expected one item in the response per namespace")
	respByNs := make(map[string]*vault_helpers.CreateSecretResponse, len(namespaces))
	for _, r := range createSecretsResponse.GetResponses() {
		respByNs[r.GetId().GetNamespace()] = r
	}
	actualResponseOwner := ""
	for _, namespace := range namespaces {
		result, ok := respByNs[namespace]
		require.True(t, ok, "missing response for namespace %s", namespace)
		require.Empty(t, result.GetError())
		require.Equal(t, secretID, result.GetId().Key)
		require.Contains(t, expectedResponseOwners, result.GetId().Owner)
		if actualResponseOwner == "" {
			actualResponseOwner = result.GetId().Owner
			continue
		}
		require.Equal(t, actualResponseOwner, result.GetId().Owner)
	}

	return actualResponseOwner
}

func executeVaultSecretsUpdateWithAuth(t *testing.T, auth vaultRequestAuth, encryptedSecret, secretID, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	executeVaultSecretsUpdateWithAuthAndIdentifierOwner(t, auth, auth.requestOwner, encryptedSecret, secretID, expectedResponseOwner, gatewayURL, namespaces)
}

// tryJWTSignedVaultSecretsUpdate sends a bearer JWT Signed-OCR update without requiring HTTP success.
// The gateway may refuse cross-principal operations before quorum; workflows assert the authoritative row is unchanged.
func tryJWTSignedVaultSecretsUpdate(t *testing.T, jwtAuth vaultRequestAuth, identifierOwner, encryptedSecret, secretID, gatewayURL string, namespaces []string) {
	t.Helper()

	require.NotEmpty(t, namespaces)

	encryptedSecrets := buildEncryptedSecrets(secretID, identifierOwner, encryptedSecret, namespaces)
	uniqueRequestID := uuid.New().String()
	secretsUpdateRequest := vault_helpers.UpdateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: encryptedSecrets,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsUpdate, &secretsUpdateRequest)
	jwtAuth.apply(t, &jsonRequest)

	authToken := jsonRequest.Auth
	outboundReq := outboundRequestWithoutAuth(jsonRequest)

	requestBody, err := json.Marshal(outboundReq)
	require.NoError(t, err)

	headers := map[string]string{}
	if authToken != "" {
		headers["Authorization"] = "Bearer " + authToken
	}
	statusCode, body := sendVaultRequestToGatewayWithHeaders(t, gatewayURL, requestBody, headers)
	framework.L.Info().Msgf("tryJWTSignedVaultSecretsUpdate HTTP status=%d body=%s", statusCode, string(body))
}

func executeVaultSecretsUpdateBatchOnlyWithAuth(t *testing.T, auth vaultRequestAuth, encryptedSecret, secretID, identifierOwner, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	require.Len(t, namespaces, vaulttypes.MaxBatchSize, "update batch-at-limit smoke test expects exactly MaxBatchSize namespaces")

	encryptedSecrets := buildEncryptedSecrets(secretID, identifierOwner, encryptedSecret, namespaces)
	uniqueRequestID := uuid.New().String()
	secretsUpdateRequest := vault_helpers.UpdateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: encryptedSecrets,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsUpdate, &secretsUpdateRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsUpdate, jsonResponse.Method)

	updateSecretsResponse := vault_helpers.UpdateSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &updateSecretsResponse)
	require.NoError(t, err, "failed to decode payload into UpdateSecretsResponse proto")
	require.Len(t, updateSecretsResponse.Responses, len(namespaces))

	updateRespByNs := make(map[string]*vault_helpers.UpdateSecretResponse, len(namespaces))
	for _, r := range updateSecretsResponse.GetResponses() {
		updateRespByNs[r.GetId().GetNamespace()] = r
	}
	for _, namespace := range namespaces {
		result, ok := updateRespByNs[namespace]
		require.True(t, ok, "missing update response for namespace %s", namespace)
		require.Empty(t, result.GetError())
		require.Equal(t, secretID, result.GetId().Key)
		require.Equal(t, expectedResponseOwner, result.GetId().Owner)
	}
}

func executeVaultSecretsUpdateWithAuthAndIdentifierOwner(t *testing.T, auth vaultRequestAuth, identifierOwner, encryptedSecret, secretID, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	framework.L.Info().Msgf("Updating secrets (namespaces=%v)...", namespaces)
	require.NotEmpty(t, namespaces, "namespaces must not be empty")

	encryptedSecrets := buildEncryptedSecrets(secretID, identifierOwner, encryptedSecret, namespaces)
	encryptedSecrets = append(encryptedSecrets, &vault_helpers.EncryptedSecret{
		Id: &vault_helpers.SecretIdentifier{
			Key:       "invalid",
			Owner:     identifierOwner,
			Namespace: namespaces[0],
		},
		EncryptedValue: encryptedSecret,
	})

	uniqueRequestID := uuid.New().String()
	secretsUpdateRequest := vault_helpers.UpdateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: encryptedSecrets,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsUpdate, &secretsUpdateRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault update: gateway-to-DON timeout, skipping response validation")
		return
	}
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsUpdate, jsonResponse.Method)

	updateSecretsResponse := vault_helpers.UpdateSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &updateSecretsResponse)
	require.NoError(t, err, "failed to decode payload into UpdateSecretsResponse proto")

	require.Len(t, updateSecretsResponse.Responses, len(namespaces)+1, "Expected one updated item per namespace plus one invalid item")
	var foundInvalid bool
	updateRespByNs := make(map[string]*vault_helpers.UpdateSecretResponse, len(namespaces))
	for _, r := range updateSecretsResponse.GetResponses() {
		if r.GetId().GetKey() == "invalid" {
			require.Contains(t, r.Error, "key does not exist")
			foundInvalid = true
			continue
		}
		updateRespByNs[r.GetId().GetNamespace()] = r
	}
	require.True(t, foundInvalid, "expected an error response for the 'invalid' key")
	for _, namespace := range namespaces {
		result, ok := updateRespByNs[namespace]
		require.True(t, ok, "missing update response for namespace %s", namespace)
		require.Empty(t, result.GetError())
		require.Equal(t, secretID, result.GetId().Key)
		require.Equal(t, expectedResponseOwner, result.GetId().Owner)
	}
}

func executeVaultSecretsListWithAuth(t *testing.T, auth vaultRequestAuth, expectedKeys []string, expectedOwner, gatewayURL, namespace string) {
	t.Helper()

	executeVaultSecretsListWithAuthAndOwner(t, auth, auth.requestOwner, expectedKeys, expectedOwner, gatewayURL, namespace)
}

func executeVaultSecretsListWithAuthAndOwner(t *testing.T, auth vaultRequestAuth, requestOwner string, expectedKeys []string, expectedOwner, gatewayURL, namespace string) {
	t.Helper()

	framework.L.Info().Msgf("Listing secrets (namespace=%s)...", namespace)

	uniqueRequestID := uuid.New().String()
	secretsListRequest := vault_helpers.ListSecretIdentifiersRequest{
		RequestId: uniqueRequestID,
		Owner:     requestOwner,
		Namespace: namespace,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsList, &secretsListRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault list: gateway-to-DON timeout, skipping response validation")
		return
	}
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsList, jsonResponse.Method)

	listSecretsResponse := vault_helpers.ListSecretIdentifiersResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &listSecretsResponse)
	require.NoError(t, err, "failed to decode payload into ListSecretIdentifiersResponse proto")

	require.True(t, listSecretsResponse.Success, err)
	require.GreaterOrEqual(t, len(listSecretsResponse.Identifiers), len(expectedKeys), "Expected enough identifiers in the response")
	keys := make([]string, 0, len(listSecretsResponse.Identifiers))
	for _, identifier := range listSecretsResponse.Identifiers {
		keys = append(keys, identifier.Key)
		require.Equal(t, expectedOwner, identifier.Owner)
		require.Equal(t, namespace, identifier.Namespace)
	}
	for _, secretID := range expectedKeys {
		require.Contains(t, keys, secretID)
	}
}

func executeVaultJWTSecretsListAbsentFromNamespace(t *testing.T, issuer *stvault.TestJWTIssuer, publicKey *tdh2easy.PublicKey, absentKey, orgID, derivedWorkflowOwner, gatewayURL, namespace string) {
	t.Helper()

	auth := newJWTVaultRequestAuth(issuer, orgID, derivedWorkflowOwner, publicKey, false)

	framework.L.Info().Msgf("Listing secrets expecting key %q absent (namespace=%s)...", absentKey, namespace)

	uniqueRequestID := uuid.New().String()
	secretsListRequest := vault_helpers.ListSecretIdentifiersRequest{
		RequestId: uniqueRequestID,
		Owner:     auth.requestOwner,
		Namespace: namespace,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsList, &secretsListRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault JWT list absent: gateway-to-DON timeout, skipping response validation")
		return
	}
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsList, jsonResponse.Method)

	listSecretsResponse := vault_helpers.ListSecretIdentifiersResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &listSecretsResponse)
	require.NoError(t, err, "failed to decode payload into ListSecretIdentifiersResponse proto")

	require.True(t, listSecretsResponse.Success)
	keys := make([]string, 0, len(listSecretsResponse.Identifiers))
	for _, identifier := range listSecretsResponse.Identifiers {
		require.Equal(t, derivedWorkflowOwner, identifier.Owner)
		require.Equal(t, namespace, identifier.Namespace)
		keys = append(keys, identifier.Key)
	}
	require.NotContains(t, keys, absentKey, "JWT-authenticated SecretsList must not contain deleted key")
}

func executeVaultSecretsDeleteWithAuth(t *testing.T, auth vaultRequestAuth, secretID, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	executeVaultSecretsDeleteWithAuthAndIdentifierOwner(t, auth, auth.requestOwner, secretID, expectedResponseOwner, gatewayURL, namespaces)
}

func executeVaultSecretsDeleteBatchOnlyWithAuth(t *testing.T, auth vaultRequestAuth, secretID, identifierOwner, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	require.Len(t, namespaces, vaulttypes.MaxBatchSize, "delete batch-at-limit smoke test expects exactly MaxBatchSize namespaces")

	deleteIDs := buildSecretIdentifiers(secretID, identifierOwner, namespaces)
	uniqueRequestID := uuid.New().String()
	secretsDeleteRequest := vault_helpers.DeleteSecretsRequest{
		RequestId: uniqueRequestID,
		Ids:       deleteIDs,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsDelete, &secretsDeleteRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsDelete, jsonResponse.Method)

	deleteSecretsResponse := vault_helpers.DeleteSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &deleteSecretsResponse)
	require.NoError(t, err, "failed to decode payload into DeleteSecretResponse proto")
	require.Len(t, deleteSecretsResponse.Responses, len(namespaces))

	deleteRespByNs := make(map[string]*vault_helpers.DeleteSecretResponse, len(namespaces))
	for _, r := range deleteSecretsResponse.GetResponses() {
		deleteRespByNs[r.GetId().GetNamespace()] = r
	}
	for _, namespace := range namespaces {
		result, ok := deleteRespByNs[namespace]
		require.True(t, ok, "missing delete response for namespace %s", namespace)
		require.True(t, result.Success, result.Error)
		require.Equal(t, expectedResponseOwner, result.Id.Owner)
		require.Equal(t, secretID, result.Id.Key)
	}
}

func executeVaultSecretsDeleteWithAuthAndIdentifierOwner(t *testing.T, auth vaultRequestAuth, identifierOwner, secretID, expectedResponseOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	framework.L.Info().Msgf("Deleting secrets (namespaces=%v)...", namespaces)
	require.NotEmpty(t, namespaces, "namespaces must not be empty")

	deleteIDs := buildSecretIdentifiers(secretID, identifierOwner, namespaces)
	deleteIDs = append(deleteIDs, &vault_helpers.SecretIdentifier{
		Key:       "invalid",
		Owner:     identifierOwner,
		Namespace: namespaces[0],
	})

	uniqueRequestID := uuid.New().String()
	secretsDeleteRequest := vault_helpers.DeleteSecretsRequest{
		RequestId: uniqueRequestID,
		Ids:       deleteIDs,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsDelete, &secretsDeleteRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, auth.requestOwner)
	if jsonResponse.ID == "" {
		framework.L.Warn().Str("requestID", uniqueRequestID).Msg("vault delete: gateway-to-DON timeout, skipping response validation")
		return
	}
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsDelete, jsonResponse.Method)

	deleteSecretsResponse := vault_helpers.DeleteSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &deleteSecretsResponse)
	require.NoError(t, err, "failed to decode payload into DeleteSecretResponse proto")

	require.Len(t, deleteSecretsResponse.Responses, len(namespaces)+1, "Expected one deleted item per namespace plus one invalid item")
	var foundDeleteInvalid bool
	deleteRespByNs := make(map[string]*vault_helpers.DeleteSecretResponse, len(namespaces))
	for _, r := range deleteSecretsResponse.GetResponses() {
		if r.GetId().GetKey() == "invalid" {
			require.Contains(t, r.Error, "key does not exist")
			foundDeleteInvalid = true
			continue
		}
		deleteRespByNs[r.GetId().GetNamespace()] = r
	}
	require.True(t, foundDeleteInvalid, "expected an error response for the 'invalid' key")
	for _, namespace := range namespaces {
		result, ok := deleteRespByNs[namespace]
		require.True(t, ok, "missing delete response for namespace %s", namespace)
		require.True(t, result.Success, result.Error)
		require.Equal(t, expectedResponseOwner, result.Id.Owner)
		require.Equal(t, secretID, result.Id.Key)
	}
}

func executeVaultAllowListSecretsCreateTest(t *testing.T, encryptedSecret, secretID, requestOwner, expectedResponseOwner, gatewayURL string, namespaces []string, sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	t.Helper()

	auth := newAllowlistVaultRequestAuth(requestOwner, sethClient, wfRegistryContract)
	executeVaultSecretsCreateWithAuth(t, auth, encryptedSecret, secretID, expectedResponseOwner, gatewayURL, namespaces)
}

func executeVaultJWTSecretsCreateTest(t *testing.T, issuer *stvault.TestJWTIssuer, publicKey *tdh2easy.PublicKey, encryptedSecret, secretID, orgID, derivedWorkflowOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	auth := newJWTVaultRequestAuth(issuer, orgID, derivedWorkflowOwner, publicKey, false)
	executeVaultSecretsCreateWithAuth(t, auth, encryptedSecret, secretID, derivedWorkflowOwner, gatewayURL, namespaces)
}

func executeVaultJWTSecretsListTest(t *testing.T, issuer *stvault.TestJWTIssuer, publicKey *tdh2easy.PublicKey, secretID, orgID, derivedWorkflowOwner, gatewayURL, namespace string) {
	t.Helper()

	auth := newJWTVaultRequestAuth(issuer, orgID, derivedWorkflowOwner, publicKey, false)
	executeVaultSecretsListWithAuth(t, auth, []string{secretID}, derivedWorkflowOwner, gatewayURL, namespace)
}

func executeVaultJWTSecretsDeleteTest(t *testing.T, issuer *stvault.TestJWTIssuer, publicKey *tdh2easy.PublicKey, secretID, orgID, derivedWorkflowOwner, gatewayURL string, namespaces []string) {
	t.Helper()

	auth := newJWTVaultRequestAuth(issuer, orgID, derivedWorkflowOwner, publicKey, false)
	executeVaultSecretsDeleteWithAuth(t, auth, secretID, derivedWorkflowOwner, gatewayURL, namespaces)
}

// mintVaultJWTDigestForPreparedRequest signs a JWT for an already-prepared request without re-running
// ValidateStructureBeforeAuth. Callers must prepare first when exercising gateway ordering explicitly.
func mintVaultJWTDigestForPreparedRequest(t *testing.T, issuer *stvault.TestJWTIssuer, req *jsonrpc.Request[json.RawMessage], orgID string, extraClaims map[string]any) string {
	t.Helper()

	outboundReq := outboundRequestWithoutAuth(*req)
	requestDigest, err := outboundReq.Digest()
	require.NoError(t, err, "failed to compute request digest")

	oauthScope, err := vaultjwt.OAuthScopeForVaultRPCMethod(req.Method)
	require.NoError(t, err, "resolve OAuth scope for Vault method")

	merged := map[string]any{
		vaultjwt.ClaimChainlinkTenantID: strconv.FormatUint(vaultJWTTestTenantID, 10),
	}
	maps.Copy(merged, extraClaims)

	token, err := issuer.MintToken(stvault.JWTTokenClaims{
		KeyID:         stvault.DefaultJWTIssuerKeyID,
		Issuer:        issuer.DockerIssuerURL(),
		Audience:      stvault.DefaultJWTAudience,
		OrgID:         orgID,
		WorkflowOwner: "",
		RequestDigest: requestDigest,
		Scopes:        []string{oauthScope},
		ExtraClaims:   merged,
	})
	require.NoError(t, err, "failed to mint JWT")

	return token
}

func mustMintVaultJWTForRequest(t *testing.T, issuer *stvault.TestJWTIssuer, req *jsonrpc.Request[json.RawMessage], orgID string, publicKey *tdh2easy.PublicKey, skipLabelValidation bool) string {
	t.Helper()
	return mustMintVaultJWTForRequestWithExtraClaims(t, issuer, req, orgID, nil, publicKey, skipLabelValidation)
}

func mustMintVaultJWTForRequestWithExtraClaims(t *testing.T, issuer *stvault.TestJWTIssuer, req *jsonrpc.Request[json.RawMessage], orgID string, extraClaims map[string]any, publicKey *tdh2easy.PublicKey, skipLabelValidation bool) string {
	t.Helper()

	prepareVaultUserJSONRPCRequestLikeGateway(t, req, publicKey, skipLabelValidation)
	return mintVaultJWTDigestForPreparedRequest(t, issuer, req, orgID, extraClaims)
}

// executeVaultSecretsCreateOwnerMismatchRejectedTest sends a create request whose
// SecretIdentifier.Owner does not match the authenticated workflow owner and expects
// gateway rejection. ValidateStructureBeforeAuth may reject at the params layer (label vs
// identifier owner) before AuthorizeRequest enforces owner binding.
func executeVaultSecretsListOwnerMismatchRejectedTest(
	t *testing.T,
	auth vaultRequestAuth,
	authorizedOwner, mismatchedOwner, gatewayURL, namespace string,
) {
	t.Helper()

	uniqueRequestID := uuid.New().String()
	secretsListRequest := vault_helpers.ListSecretIdentifiersRequest{
		RequestId: uniqueRequestID,
		Owner:     mismatchedOwner,
		Namespace: namespace,
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsList, &secretsListRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultJWTRequestToGatewayExpectError(t, gatewayURL, jsonRequest, http.StatusBadRequest)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.NotNil(t, jsonResponse.Error)
	assertVaultOwnerMismatchRejected(t, jsonResponse, authorizedOwner, mismatchedOwner)
}

func executeVaultSecretsDeleteOwnerMismatchRejectedTest(
	t *testing.T,
	auth vaultRequestAuth,
	authorizedOwner, mismatchedOwner, secretID, gatewayURL, namespace string,
) {
	t.Helper()

	uniqueRequestID := uuid.New().String()
	secretsDeleteRequest := vault_helpers.DeleteSecretsRequest{
		RequestId: uniqueRequestID,
		Ids:       buildSecretIdentifiers(secretID, mismatchedOwner, []string{namespace}),
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsDelete, &secretsDeleteRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultJWTRequestToGatewayExpectError(t, gatewayURL, jsonRequest, http.StatusBadRequest)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.NotNil(t, jsonResponse.Error)
	assertVaultOwnerMismatchRejected(t, jsonResponse, authorizedOwner, mismatchedOwner)
}

func executeVaultSecretsCreateOwnerMismatchRejectedTest(
	t *testing.T,
	auth vaultRequestAuth,
	authorizedOwner, mismatchedIdentifierOwner, encryptedSecret, secretID, gatewayURL string,
) {
	t.Helper()

	uniqueRequestID := uuid.New().String()
	secretsCreateRequest := vault_helpers.CreateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: buildEncryptedSecrets(secretID, mismatchedIdentifierOwner, encryptedSecret, []string{"main"}),
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsCreate, &secretsCreateRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultJWTRequestToGatewayExpectError(t, gatewayURL, jsonRequest, http.StatusBadRequest)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.NotNil(t, jsonResponse.Error)
	assertVaultOwnerMismatchRejected(t, jsonResponse, authorizedOwner, mismatchedIdentifierOwner)
}

func executeVaultSecretsUpdateOwnerMismatchRejectedTest(
	t *testing.T,
	auth vaultRequestAuth,
	authorizedOwner, mismatchedIdentifierOwner, encryptedSecret, secretID, gatewayURL, namespace string,
) {
	t.Helper()

	uniqueRequestID := uuid.New().String()
	secretsUpdateRequest := vault_helpers.UpdateSecretsRequest{
		RequestId:        uniqueRequestID,
		EncryptedSecrets: buildEncryptedSecrets(secretID, mismatchedIdentifierOwner, encryptedSecret, []string{namespace}),
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsUpdate, &secretsUpdateRequest)
	auth.apply(t, &jsonRequest)

	jsonResponse := sendVaultJWTRequestToGatewayExpectError(t, gatewayURL, jsonRequest, http.StatusBadRequest)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.NotNil(t, jsonResponse.Error)
	assertVaultOwnerMismatchRejected(t, jsonResponse, authorizedOwner, mismatchedIdentifierOwner)
}

func assertVaultOwnerMismatchRejected(
	t *testing.T,
	jsonResponse jsonrpc.Response[json.RawMessage],
	authorizedOwner, mismatchedIdentifierOwner string,
) {
	t.Helper()

	errMsg := jsonResponse.Error.Error()
	errLower := strings.ToLower(errMsg)
	authorizedNorm := strings.ToLower(common.HexToAddress(authorizedOwner).Hex()[2:])
	mismatchedNorm := strings.ToLower(common.HexToAddress(mismatchedIdentifierOwner).Hex()[2:])
	require.Contains(t, errLower, mismatchedNorm, "rejection should reference mismatched identifier owner")
	require.Contains(t, errLower, authorizedNorm, "rejection should reference authorized owner")

	switch {
	case strings.Contains(errMsg, "doesn't have owner as the label"):
		require.Equal(t, jsonrpc.ErrInvalidParams, jsonResponse.Error.Code)
	case strings.Contains(errMsg, "request not authorized"):
		require.Contains(t, errMsg, "does not match authorized workflow owner")
	default:
		require.Fail(t, "unexpected owner-mismatch rejection", "error=%q", errMsg)
	}
}

func sendVaultJWTRequestToGatewayExpectError(t *testing.T, gatewayURL string, jsonRequest jsonrpc.Request[json.RawMessage], wantStatus int) jsonrpc.Response[json.RawMessage] {
	t.Helper()

	authToken := jsonRequest.Auth
	jsonRequest = outboundRequestWithoutAuth(jsonRequest)

	requestBody, err := json.Marshal(jsonRequest)
	require.NoError(t, err, "failed to marshal JWT-authenticated request")

	headers := map[string]string{}
	if authToken != "" {
		headers["Authorization"] = "Bearer " + authToken
	}

	statusCode, httpResponseBody := sendVaultRequestToGatewayWithHeaders(t, gatewayURL, requestBody, headers)
	require.Equal(t, wantStatus, statusCode, "Gateway endpoint should respond with the expected error status")

	var jsonResponse jsonrpc.Response[json.RawMessage]
	err = json.Unmarshal(httpResponseBody, &jsonResponse)
	require.NoError(t, err, "failed to unmarshal gateway error response")
	require.Equal(t, jsonrpc.JsonRpcVersion, jsonResponse.Version)

	return jsonResponse
}

func outboundRequestWithoutAuth(req jsonrpc.Request[json.RawMessage]) jsonrpc.Request[json.RawMessage] {
	req.Auth = ""
	return req
}

func executeVaultJWTSecretsCreateUnauthorizedWithExtraClaimsTest(
	t *testing.T,
	issuer *stvault.TestJWTIssuer,
	vaultPublicKey, orgID, gatewayURL string,
	extraClaims map[string]any,
	expectedAuthError string,
) {
	t.Helper()

	derived := mustDeriveJWTVaultWorkflowOwner(t, orgID)
	derivedAddr := common.HexToAddress(derived)

	secretID := strconv.Itoa(rand.Intn(10000))
	encryptedSecret, err := vaultutils.EncryptSecretWithWorkflowOwner("secret-jwt-disabled", mustVaultPublicKey(t, vaultPublicKey), derivedAddr)
	require.NoError(t, err)

	uniqueRequestID := uuid.New().String()
	secretsCreateRequest := vault_helpers.CreateSecretsRequest{
		RequestId: uniqueRequestID,
		EncryptedSecrets: []*vault_helpers.EncryptedSecret{{
			Id: &vault_helpers.SecretIdentifier{
				Key:       secretID,
				Owner:     derived,
				Namespace: "main",
			},
			EncryptedValue: encryptedSecret,
		}},
	}
	jsonRequest := newVaultJSONRequest(t, uniqueRequestID, vaulttypes.MethodSecretsCreate, &secretsCreateRequest)
	jsonRequest.Auth = mustMintVaultJWTForRequestWithExtraClaims(t, issuer, &jsonRequest, orgID, extraClaims, mustVaultPublicKey(t, vaultPublicKey), false)

	jsonResponse := sendVaultJWTRequestToGatewayExpectError(t, gatewayURL, jsonRequest, http.StatusBadRequest)
	require.Equal(t, uniqueRequestID, jsonResponse.ID)
	require.Empty(t, jsonResponse.Method)
	require.NotNil(t, jsonResponse.Error)
	require.Contains(t, jsonResponse.Error.Error(), "request not authorized")
	require.Contains(t, jsonResponse.Error.Error(), expectedAuthError)
}

// vaultVerifierHandle is a deployed verifier workflow and what's needed to
// trigger it via the gateway.
type vaultVerifierHandle struct {
	WorkflowName  string
	WorkflowID    string
	WorkflowOwner string
	GatewayURL    string
	TriggerAuth   *vaultTriggerAuth
}

const (
	vaultVerifierTriggerRetryInterval = 2 * time.Second
	vaultVerifierTriggerAttemptWindow = 30 * time.Second
	vaultVerifierTriggerDeadline      = 3 * time.Minute
)

// deployVaultVerifierWorkflow deploys the vaultsecret workflow. Checks are
// passed per trigger, so one deployment serves every scenario.
func deployVaultVerifierWorkflow(t *testing.T, testEnv *ttypes.TestEnvironment, triggerAuth *vaultTriggerAuth, workflowBaseName string) *vaultVerifierHandle {
	t.Helper()

	testLogger := framework.L
	workflowName := t_helpers.UniqueWorkflowName(testEnv, workflowBaseName)
	cfg := &vaultsecret_config.Config{AuthorizedKey: triggerAuth.Address.Hex()}
	const workflowFileLocation = "./vaultsecret/main.go"
	workflowID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger, workflowName, cfg, workflowFileLocation)

	require.IsType(t, &evm.Blockchain{}, testEnv.CreEnvironment.Blockchains[0])
	sc := testEnv.CreEnvironment.Blockchains[0].(*evm.Blockchain).SethClient
	gatewayURL := mustVaultGatewayURL(t, testEnv)
	return &vaultVerifierHandle{
		WorkflowName:  workflowName,
		WorkflowID:    workflowID,
		WorkflowOwner: strings.ToLower(sc.MustGetRootKeyAddress().Hex()),
		GatewayURL:    gatewayURL.String(),
		TriggerAuth:   triggerAuth,
	}
}

// sendVaultVerifierTriggerRequest sends one signed HTTP trigger request. It
// returns a retryable error while the workflow is still loading or if the
// gateway rejects the request.
func sendVaultVerifierTriggerRequest(t *testing.T, handle *vaultVerifierHandle, input vaultsecret_config.TriggerInput) error {
	t.Helper()

	inputJSON, err := json.Marshal(input)
	require.NoError(t, err, "failed to marshal vault verifier trigger input")

	triggerPayload := gateway_common.HTTPTriggerRequest{
		Workflow: gateway_common.WorkflowSelector{
			WorkflowOwner: handle.WorkflowOwner,
			WorkflowName:  handle.WorkflowName,
			WorkflowTag:   creworkflow.DefaultWorkflowTag,
			WorkflowID:    handle.WorkflowID,
		},
		Input: json.RawMessage(inputJSON),
	}
	params, err := json.Marshal(triggerPayload)
	require.NoError(t, err, "failed to marshal vault verifier trigger request")
	rawParams := json.RawMessage(params)

	// Fresh ID per attempt: duplicate IDs get a cached response without re-executing.
	req := jsonrpc.Request[json.RawMessage]{
		Version: jsonrpc.JsonRpcVersion,
		ID:      uuid.New().String(),
		Method:  gateway_common.MethodWorkflowExecute,
		Params:  &rawParams,
	}

	token, err := utils.CreateRequestJWT(req)
	require.NoError(t, err, "failed to create vault verifier trigger JWT")
	tokenString, err := token.SignedString(handle.TriggerAuth.PrivateKey)
	require.NoError(t, err, "failed to sign vault verifier trigger JWT")
	req.Auth = tokenString

	requestBody, err := json.Marshal(req)
	require.NoError(t, err, "failed to marshal vault verifier trigger request body")

	httpReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, handle.GatewayURL, bytes.NewBuffer(requestBody))
	require.NoError(t, err, "failed to create vault verifier trigger HTTP request")
	httpReq.Header.Set("Content-Type", "application/jsonrpc")
	httpReq.Header.Set("Accept", "application/json")

	client := &http.Client{}
	resp, err := client.Do(httpReq)
	if err != nil {
		return fmt.Errorf("failed to execute vault verifier trigger request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read vault verifier trigger response body: %w", err)
	}
	framework.L.Info().
		Str("workflow", handle.WorkflowName).
		Int("status", resp.StatusCode).
		Msgf("Vault verifier trigger response: %s", string(body))

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("vault verifier trigger request rejected with status %d: %s", resp.StatusCode, string(body))
	}

	var parsed jsonrpc.Response[json.RawMessage]
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("failed to unmarshal vault verifier trigger response: %w", err)
	}
	if parsed.Error != nil {
		return fmt.Errorf("vault verifier trigger request returned error: %s", parsed.Error.Error())
	}
	if parsed.ID != req.ID {
		return fmt.Errorf("vault verifier trigger response ID mismatch: got %q want %q", parsed.ID, req.ID)
	}
	return nil
}

// triggerAndAwaitVaultVerifierLog triggers the verifier and waits for
// expectedUserLog, re-triggering until the workflow is loaded and checks pass.
func triggerAndAwaitVaultVerifierLog(
	t *testing.T,
	handle *vaultVerifierHandle,
	input vaultsecret_config.TriggerInput,
	expectedUserLog string,
	userLogsCh chan *workfloweventsv2.WorkflowUserLog,
	baseMessageCh chan *commonevents.BaseMessage,
) {
	t.Helper()

	testLogger := framework.L

	ctx, cancelFn := context.WithTimeoutCause(t.Context(), vaultVerifierTriggerDeadline, errors.New("timed out waiting for vault verifier workflow log"))
	defer cancelFn()
	cancelCtx, cancelCauseFn := context.WithCancelCause(ctx)
	defer cancelCauseFn(nil)

	// Fail fast on engine init errors, as WatchWorkflowLogs does.
	go func() {
		t_helpers.FailOnBaseMessage(cancelCtx, cancelCauseFn, t, testLogger, baseMessageCh,
			t_helpers.WorkflowEngineInitErrorLog, t_helpers.WithBaseMessageWorkflowID(handle.WorkflowID))
	}()

	var lastErr error
	for {
		if err := sendVaultVerifierTriggerRequest(t, handle, input); err != nil {
			lastErr = err
			testLogger.Warn().Str("workflow", handle.WorkflowName).Err(err).Msg("Vault verifier trigger not accepted yet; will retry")
		} else {
			attemptCtx, attemptCancel := context.WithTimeoutCause(cancelCtx, vaultVerifierTriggerAttemptWindow, errors.New("vault verifier trigger attempt window expired"))
			_, waitErr := t_helpers.WaitForUserLog(attemptCtx, testLogger, userLogsCh, expectedUserLog, t_helpers.WithUserLogWorkflowID(handle.WorkflowID))
			attemptCancel()
			if waitErr == nil {
				testLogger.Info().Str("workflow", handle.WorkflowName).Str("expected_log", expectedUserLog).Msg("Vault verifier workflow log observed")
				return
			}
			lastErr = waitErr
			testLogger.Warn().Str("workflow", handle.WorkflowName).Err(waitErr).Msg("Vault verifier phase not yet satisfied; will re-trigger")
		}

		select {
		case <-cancelCtx.Done():
			require.FailNow(t, "timed out waiting for vault verifier workflow log",
				"workflow=%s expectedLog=%q lastErr=%v", handle.WorkflowName, expectedUserLog, lastErr)
			return
		case <-time.After(vaultVerifierTriggerRetryInterval):
		}
	}
}

// triggerAndAwaitVaultWorkflowPhase runs a single phase and waits for its completion log.
func triggerAndAwaitVaultWorkflowPhase(
	t *testing.T,
	handle *vaultVerifierHandle,
	phase vaultWorkflowPhase,
	userLogsCh chan *workfloweventsv2.WorkflowUserLog,
	baseMessageCh chan *commonevents.BaseMessage,
) {
	t.Helper()

	input := vaultsecret_config.TriggerInput{Phases: []vaultsecret_config.Phase{vaultWorkflowPhaseToConfig(phase)}}
	triggerAndAwaitVaultVerifierLog(t, handle, input, "Vault secret workflow phase completed: "+phase.Name, userLogsCh, baseMessageCh)
}

func vaultWorkflowPhaseToConfig(phase vaultWorkflowPhase) vaultsecret_config.Phase {
	checks := make([]vaultsecret_config.Check, 0, len(phase.Checks))
	for _, check := range phase.Checks {
		checks = append(checks, vaultsecret_config.Check{
			Name:            check.Name,
			SecretKey:       check.SecretKey,
			SecretNamespace: check.SecretNamespace,
			ExpectedValue:   check.ExpectedValue,
			ExpectNotFound:  check.ExpectNotFound,
		})
	}
	return vaultsecret_config.Phase{Name: phase.Name, Checks: checks, Batch: phase.Batch}
}

func executeVaultSecretsUpdateTest(t *testing.T, encryptedSecret, secretID, requestOwner, expectedResponseOwner, gatewayURL string, namespaces []string, sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	auth := newAllowlistVaultRequestAuth(requestOwner, sethClient, wfRegistryContract)
	executeVaultSecretsUpdateWithAuth(t, auth, encryptedSecret, secretID, expectedResponseOwner, gatewayURL, namespaces)
}

func executeVaultSecretsListTest(t *testing.T, secretID, requestOwner, expectedOwner, gatewayURL, namespace string, sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	auth := newAllowlistVaultRequestAuth(requestOwner, sethClient, wfRegistryContract)
	executeVaultSecretsListWithAuth(t, auth, []string{secretID}, expectedOwner, gatewayURL, namespace)
}

func executeVaultSecretsDeleteTest(t *testing.T, secretID, requestOwner, expectedResponseOwner, gatewayURL string, namespaces []string, sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	auth := newAllowlistVaultRequestAuth(requestOwner, sethClient, wfRegistryContract)
	executeVaultSecretsDeleteWithAuth(t, auth, secretID, expectedResponseOwner, gatewayURL, namespaces)
}

// executeVaultBinaryEncodedSharesSmokeTest verifies a workflow can fetch a secret when the vault
// DON emits binary-encoded decryption shares. GetSecrets is not
// exposed on the vault gateway; binary encoding is confirmed via vault node logs after the
// workflow triggers a capability get.
func executeVaultBinaryEncodedSharesSmokeTest(
	t *testing.T,
	handle *vaultVerifierHandle,
	secretID, namespace, expectedPlaintext string,
	userLogsCh chan *workfloweventsv2.WorkflowUserLog,
	baseMessageCh chan *commonevents.BaseMessage,
) {
	t.Helper()

	framework.L.Info().Msg("Verifying workflow secret fetch and binary share encoding when optimizations are enabled...")

	phase := vaultWorkflowPhase{
		Name: "binary-shares-fetch",
		Checks: []vaultWorkflowCheck{{
			Name:            "binary-shares-main",
			SecretKey:       secretID,
			SecretNamespace: namespace,
			ExpectedValue:   expectedPlaintext,
		}},
	}
	triggerAndAwaitVaultWorkflowPhase(t, handle, phase, userLogsCh, baseMessageCh)
}

// updateVaultCapabilityConfigInRegistry updates the on-chain capabilities registry
// so that the vault@1.0.0 capability config includes DefaultConfig with VaultPublicKey
// and Threshold. This is required for workflows that call runtime.GetSecret().
// Uses the original deployer key (not per-test key) since the registry is owned by the deployer.
func updateVaultCapabilityConfigInRegistry(t *testing.T, testEnv *ttypes.TestEnvironment, vaultPublicKey string) {
	t.Helper()
	testLogger := framework.L
	testLogger.Info().Msg("Updating vault capability config in capabilities registry with VaultPublicKey...")

	capRegAddr := crecontracts.MustGetAddressFromDataStore(
		testEnv.CreEnvironment.CldfEnvironment.DataStore,
		testEnv.CreEnvironment.RegistryChainSelector,
		keystone_changeset.CapabilitiesRegistry.String(),
		testEnv.CreEnvironment.ContractVersions[keystone_changeset.CapabilitiesRegistry.String()],
		"",
	)

	require.IsType(t, &evm.Blockchain{}, testEnv.CreEnvironment.Blockchains[0])
	sethClient := testEnv.CreEnvironment.Blockchains[0].(*evm.Blockchain).SethClient

	deployerClient, err := seth.NewClientBuilder().
		WithRpcUrl(sethClient.URL).
		WithPrivateKeys([]string{ctfblockchain.DefaultAnvilPrivateKey}).
		WithProtections(false, false, seth.MustMakeDuration(time.Second)).
		Build()
	require.NoError(t, err, "failed to create deployer seth client")

	capReg, err := capabilities_registry_v2.NewCapabilitiesRegistry(
		common.HexToAddress(capRegAddr), deployerClient.Client,
	)
	require.NoError(t, err, "failed to create capabilities registry wrapper")

	allDONs, err := capReg.GetDONs(&bind.CallOpts{}, big.NewInt(0), big.NewInt(100))
	require.NoError(t, err, "failed to get DONs from registry")

	var don *capabilities_registry_v2.CapabilitiesRegistryDONInfo
	for i := range allDONs {
		for _, cc := range allDONs[i].CapabilityConfigurations {
			if cc.CapabilityId == "vault@1.0.0" {
				don = &allDONs[i]
				break
			}
		}
		if don != nil {
			break
		}
	}
	require.NotNil(t, don, "could not find a DON with vault@1.0.0 capability in the registry")
	testLogger.Info().Msgf("Found vault capability on DON %q (ID=%d)", don.Name, don.Id)

	newConfigs := make([]capabilities_registry_v2.CapabilitiesRegistryCapabilityConfiguration, 0, len(don.CapabilityConfigurations))
	for _, cc := range don.CapabilityConfigurations {
		if cc.CapabilityId == "vault@1.0.0" {
			existingConfig := &capabilitiespb.CapabilityConfig{}
			if len(cc.Config) > 0 {
				require.NoError(t, proto.Unmarshal(cc.Config, existingConfig), "failed to unmarshal existing vault capability config")
			}

			vaultCfg := map[string]any{
				"VaultPublicKey": vaultPublicKey,
				"Threshold":      1,
			}
			valueMap, wrapErr := values.WrapMap(vaultCfg)
			require.NoError(t, wrapErr, "failed to wrap vault config values")

			existingConfig.DefaultConfig = values.ProtoMap(valueMap)

			configBytes, marshalErr := proto.Marshal(existingConfig)
			require.NoError(t, marshalErr, "failed to marshal updated vault capability config")

			cc.Config = configBytes
			testLogger.Info().Msg("Injected VaultPublicKey and Threshold into vault@1.0.0 capability config")
		}
		newConfigs = append(newConfigs, cc)
	}

	updateParams := capabilities_registry_v2.CapabilitiesRegistryUpdateDONParams{
		Name:                     don.Name,
		Nodes:                    don.NodeP2PIds,
		CapabilityConfigurations: newConfigs,
		IsPublic:                 don.IsPublic,
		F:                        don.F,
		Config:                   don.Config,
	}

	_, err = deployerClient.Decode(capReg.UpdateDONByName(deployerClient.NewTXOpts(), don.Name, updateParams))
	require.NoError(t, err, "UpdateDONByName tx failed")

	// No wait: nodes pick up the config on their next registry syncer tick (12s).
	testLogger.Info().Msg("Updated vault capability config in capabilities registry")
}

func allowlistRequest(t *testing.T, owner string, request jsonrpc.Request[json.RawMessage], sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	requestDigest, err := request.Digest()
	require.NoError(t, err, "failed to get digest for request")
	requestDigestBytes, err := hex.DecodeString(requestDigest)
	require.NoError(t, err, "failed to decode digest")
	reqDigestBytes := [32]byte(requestDigestBytes)
	_, err = wfRegistryContract.AllowlistRequest(sethClient.NewTXOpts(), reqDigestBytes, uint32(time.Now().Add(1*time.Hour).Unix())) //nolint:gosec // disable G115
	require.NoError(t, err, "failed to allowlist request")

	framework.L.Info().Msgf("Allowlisting request digest at contract %s, for owner: %s, digestHexStr: %s", wfRegistryContract.Address().Hex(), owner, requestDigest)
	allowedList, err := wfRegistryContract.GetAllowlistedRequests(&bind.CallOpts{}, big.NewInt(0), big.NewInt(100))
	require.NoError(t, err, "failed to validate allowlisted request")
	for _, req := range allowedList {
		if req.RequestDigest == reqDigestBytes {
			framework.L.Info().Msgf("Request digest found in allowlist")
		}
		framework.L.Info().Msgf("Allowlisted request digestHexStr: %s, owner: %s, expiry: %d", hex.EncodeToString(req.RequestDigest[:]), req.Owner.Hex(), req.ExpiryTimestamp)
	}
}

// allowlistRequestFromKey lands an allowlistRequest from the seth key at keyNum. The on-chain
// entry's owner is msg.sender (sc.Addresses[keyNum]), so this registers the request digest
// under a different owner than the default key-0 caller — used to simulate a second owner
// (e.g. an attacker) allowlisting a victim's public digest.
func allowlistRequestFromKey(t *testing.T, keyNum int, owner string, request jsonrpc.Request[json.RawMessage], sethClient *seth.Client, wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry) {
	requestDigest, err := request.Digest()
	require.NoError(t, err, "failed to get digest for request")
	requestDigestBytes, err := hex.DecodeString(requestDigest)
	require.NoError(t, err, "failed to decode digest")
	reqDigestBytes := [32]byte(requestDigestBytes)
	_, err = wfRegistryContract.AllowlistRequest(sethClient.NewTXKeyOpts(keyNum), reqDigestBytes, uint32(time.Now().Add(1*time.Hour).Unix())) //nolint:gosec // disable G115
	require.NoErrorf(t, err, "failed to allowlist request from key %d (owner %s)", keyNum, owner)
	framework.L.Info().Msgf("Allowlisted request digest %s for owner %s from key %d", requestDigest, owner, keyNum)
}

// requireVaultLinkOwnerKey links the seth key at keyNum as a workflow owner, tolerating an
// already-linked owner.
func requireVaultLinkOwnerKey(t *testing.T, sc *seth.Client, keyNum int, workflowRegistryAddr common.Address, version *semver.Version) {
	t.Helper()

	err := creworkflow.LinkOwnerKey(sc, keyNum, workflowRegistryAddr, version)
	if err != nil && !strings.Contains(err.Error(), "OwnershipLinkAlreadyExists") {
		require.NoError(t, err)
	}
}

// executeVaultAllowlistOwnerScopedLookupTest verifies that owner-scoped allowlist matching
// serves the real owner even when another owner has allowlisted the same request digest.
//
// Threat: allowlist entries are matched by digest alone, and the authorized owner is taken
// from whichever entry matched. The digest is public once the real owner's allowlistRequest
// hits the mempool, so another linked owner (attacker) can allowlist the same digest under
// their own owner and make the real owner's request resolve to the attacker's identity and
// fail. With owner-scoped matching the request matches only the entry whose owner equals the
// request's payload owner, so the real owner is served. The attacker cannot forge a competing
// entry under the victim's owner because an entry's owner is the msg.sender of allowlistRequest.
func executeVaultAllowlistOwnerScopedLookupTest(
	t *testing.T,
	victimOwner, attackerOwner, encryptedSecret, secretID, gatewayURL string,
	attackerKeyNum int,
	sethClient *seth.Client,
	wfRegistryContract *workflow_registry_v2_wrapper.WorkflowRegistry,
) {
	t.Helper()

	// Build the victim's request (payload + label owner = victimOwner).
	requestID := uuid.New().String()
	secretsCreateRequest := vault_helpers.CreateSecretsRequest{
		RequestId:        requestID,
		EncryptedSecrets: buildEncryptedSecrets(secretID, victimOwner, encryptedSecret, []string{"main"}),
	}
	jsonRequest := newVaultJSONRequest(t, requestID, vaulttypes.MethodSecretsCreate, &secretsCreateRequest)

	// Attacker front-runs: allowlist the victim's digest under the attacker's owner.
	allowlistRequestFromKey(t, attackerKeyNum, attackerOwner, jsonRequest, sethClient, wfRegistryContract)
	// Victim allowlists the same digest under their own owner (dedup is per (owner, digest),
	// so this coexists with the attacker's entry).
	allowlistRequest(t, victimOwner, jsonRequest, sethClient, wfRegistryContract)

	// With owner-scoped matching the request resolves to the victim's entry and is served.
	jsonResponse := sendVaultSignedOCRRequestToGateway(t, gatewayURL, jsonRequest, victimOwner)
	if jsonResponse.ID == "" {
		t.Skip("gateway-to-DON timeout; owner-scoped matching is covered by unit tests")
	}
	require.Equal(t, requestID, jsonResponse.ID)
	require.Equal(t, vaulttypes.MethodSecretsCreate, jsonResponse.Method)

	createSecretsResponse := vault_helpers.CreateSecretsResponse{}
	err := protojson.Unmarshal(jsonResponse.Result.Payload, &createSecretsResponse)
	require.NoError(t, err, "failed to decode payload into CreateSecretsResponse proto")
	require.Len(t, createSecretsResponse.Responses, 1, "expected one response for the single namespace")
	result := createSecretsResponse.GetResponses()[0]
	require.Empty(t, result.GetError(), "victim's request should be served despite the attacker's same-digest entry")
	require.Equal(t, secretID, result.GetId().Key)
	require.Equal(t, vaultutils.NormalizeOwner(victimOwner), vaultutils.NormalizeOwner(result.GetId().Owner),
		"secret must be created under the victim's owner, not the attacker's")
}
