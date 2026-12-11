package environment

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"

	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	gateway_common "github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	"github.com/smartcontractkit/chainlink-testing-framework/framework/components/blockchain"
	creworkflow "github.com/smartcontractkit/chainlink/system-tests/lib/cre/workflow"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

// httpTriggerWorkflowCmd sends one signed request to a deployed workflow's HTTP
// trigger through the gateway.
func httpTriggerWorkflowCmd() *cobra.Command {
	var (
		workflowNameFlag  string
		workflowOwnerFlag string
		workflowTagFlag   string
		inputFlag         string
		gatewayURLFlag    string
		privateKeyFlag    string
		timeoutFlag       time.Duration
	)

	cmd := &cobra.Command{
		Use:   "http-trigger",
		Short: "Sends a signed request to a workflow's HTTP trigger",
		Long: `Sends a signed request to a deployed workflow's HTTP trigger through the gateway.
The workflow is selected by owner, name and tag. The request is signed with the
private key, whose address must be one of the trigger's authorized keys.`,
		Example:          `  go run . env workflow http-trigger -n kyc_check_demo -i '{"applicantID":"alice"}'`,
		PersistentPreRun: globalPreRunFunc,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !json.Valid([]byte(inputFlag)) {
				return errors.New("❌ --input must be valid JSON")
			}

			gatewayURL := gatewayURLFlag
			if gatewayURL == "" {
				resolver, err := TryLoadLocalCREStateResolver()
				if err != nil {
					return errors.Wrap(err, "❌ failed to load local CRE state")
				}
				if resolver == nil {
					return errors.New("❌ no local CRE state found, start the environment or pass --gateway-url")
				}
				if gatewayURL, err = resolver.GatewayURL(); err != nil {
					return errors.Wrap(err, "❌ failed to resolve gateway URL")
				}
			}

			key, err := crypto.HexToECDSA(strings.TrimPrefix(privateKeyFlag, "0x"))
			if err != nil {
				return errors.Wrap(err, "❌ invalid --private-key")
			}
			req, err := newHTTPTriggerRequest(gateway_common.WorkflowSelector{
				WorkflowOwner: strings.ToLower(workflowOwnerFlag),
				WorkflowName:  workflowNameFlag,
				WorkflowTag:   workflowTagFlag,
			}, json.RawMessage(inputFlag), key)
			if err != nil {
				return err
			}

			body, err := json.Marshal(req)
			if err != nil {
				return errors.Wrap(err, "failed to marshal request")
			}
			httpReq, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, gatewayURL, bytes.NewReader(body))
			if err != nil {
				return errors.Wrap(err, "failed to create request")
			}
			httpReq.Header.Set("Content-Type", "application/jsonrpc")
			httpReq.Header.Set("Accept", "application/json")

			resp, err := (&http.Client{Timeout: timeoutFlag}).Do(httpReq)
			if err != nil {
				return errors.Wrapf(err, "❌ request to %s failed", gatewayURL)
			}
			defer resp.Body.Close()
			respBody, err := io.ReadAll(resp.Body)
			if err != nil {
				return errors.Wrap(err, "failed to read response")
			}

			var rpcResp jsonrpc.Response[json.RawMessage]
			if err := json.Unmarshal(respBody, &rpcResp); err == nil && rpcResp.Error != nil {
				return fmt.Errorf("❌ gateway rejected the request (HTTP %d): %s", resp.StatusCode, rpcResp.Error.Message)
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("❌ gateway returned HTTP %d: %s", resp.StatusCode, string(respBody))
			}
			fmt.Printf("✅ Workflow %s triggered: %s\n", workflowNameFlag, string(respBody))
			return nil
		},
	}

	cmd.Flags().StringVarP(&workflowNameFlag, "name", "n", "", "Workflow name")
	cmd.Flags().StringVarP(&inputFlag, "input", "i", "{}", "JSON input passed to the trigger")
	cmd.Flags().StringVarP(&workflowOwnerFlag, "workflow-owner-address", "d", DefaultWorkflowOwnerAddress, "Workflow owner address")
	cmd.Flags().StringVar(&workflowTagFlag, "workflow-tag", creworkflow.DefaultWorkflowTag, "Workflow tag the workflow was deployed with")
	cmd.Flags().StringVarP(&gatewayURLFlag, "gateway-url", "g", "", "Gateway URL (if not provided, URL from the state file will be used)")
	cmd.Flags().StringVarP(&privateKeyFlag, "private-key", "k", blockchain.DefaultAnvilPrivateKey, "Private key that signs the request. Its address must be an authorized key of the trigger")
	cmd.Flags().DurationVar(&timeoutFlag, "timeout", 30*time.Second, "Request timeout")

	if err := cmd.MarkFlagRequired("name"); err != nil {
		panic(err)
	}

	return cmd
}

// newHTTPTriggerRequest builds a workflow execute request for the workflow
// and signs it with key.
func newHTTPTriggerRequest(workflow gateway_common.WorkflowSelector, input json.RawMessage, key *ecdsa.PrivateKey) (jsonrpc.Request[json.RawMessage], error) {
	params, err := json.Marshal(gateway_common.HTTPTriggerRequest{Workflow: workflow, Input: input})
	if err != nil {
		return jsonrpc.Request[json.RawMessage]{}, errors.Wrap(err, "failed to marshal trigger request")
	}
	raw := json.RawMessage(params)
	req := jsonrpc.Request[json.RawMessage]{
		Version: jsonrpc.JsonRpcVersion,
		Method:  gateway_common.MethodWorkflowExecute,
		Params:  &raw,
		ID:      uuid.NewString(),
	}
	token, err := utils.CreateRequestJWT(req)
	if err != nil {
		return req, errors.Wrap(err, "failed to create request JWT")
	}
	if req.Auth, err = token.SignedString(key); err != nil {
		return req, errors.Wrap(err, "failed to sign request JWT")
	}
	return req, nil
}
