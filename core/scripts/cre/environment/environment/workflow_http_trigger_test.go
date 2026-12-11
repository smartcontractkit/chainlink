package environment

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	gateway_common "github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	"github.com/smartcontractkit/chainlink-testing-framework/framework/components/blockchain"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

func TestNewHTTPTriggerRequest_SignedByDefaultOwner(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(blockchain.DefaultAnvilPrivateKey, "0x"))
	require.NoError(t, err)

	selector := gateway_common.WorkflowSelector{WorkflowOwner: DefaultWorkflowOwnerAddress, WorkflowName: "kyc_check_demo", WorkflowTag: "some-tag"}
	req, err := newHTTPTriggerRequest(selector, json.RawMessage(`{"applicantID":"alice"}`), key)
	require.NoError(t, err)

	_, signer, err := utils.VerifyRequestJWT(req.Auth, req)
	require.NoError(t, err)
	require.Equal(t, DefaultWorkflowOwnerAddress, strings.ToLower(signer.Hex()))

	var params gateway_common.HTTPTriggerRequest
	require.NoError(t, json.Unmarshal(*req.Params, &params))
	require.Equal(t, selector, params.Workflow)
	require.JSONEq(t, `{"applicantID":"alice"}`, string(params.Input))
}
