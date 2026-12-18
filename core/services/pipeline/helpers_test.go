package pipeline

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/smartcontractkit/chainlink-evm/pkg/chains/legacyevm"
	"github.com/smartcontractkit/chainlink/v2/core/bridges"
	"github.com/smartcontractkit/chainlink/v2/core/services/pipeline/bridgeconn"
)

const (
	DotStr = `
        // data source 1
        ds1          [type=bridge name=voter_turnout];
        ds1_parse    [type=jsonparse path="one,two"];
        ds1_multiply [type=multiply times=1.23];

        // data source 2
        ds2          [type=http method=GET url="https://chain.link/voter_turnout/USA-2020" requestData=<{"hi": "hello"}>];
        ds2_parse    [type=jsonparse path="three,four"];
        ds2_multiply [type=multiply times=4.56];

        ds1 -> ds1_parse -> ds1_multiply;
        ds2 -> ds2_parse -> ds2_multiply -> answer1;

        answer1 [type=median	index=0 input1="$(ds1_multiply)" input2="$(ds2_multiply)"];
        answer2 [type=bridge 	name=election_winner	index=1];
    `
)

func (t *BridgeTask) HelperSetDependencies(
	config Config,
	bridgeConfig BridgeConfig,
	orm bridges.ORM,
	specID int32,
	id uuid.UUID,
	httpClient *http.Client,
) {
	t.config = config
	t.bridgeConfig = bridgeConfig
	t.orm = orm
	t.uuid = id
	t.httpClient = httpClient
	t.specID = specID
}

func (t *BridgeTask) HelperSetBridgeConnManager(bridgeConnManager bridgeconn.BridgeConnManager) {
	t.bridgeConnManager = bridgeConnManager
}

// TestingSetBridgeCacheDisabled toggles the bridge task's cache-disabled flag for
// tests in external test packages (e.g. pipeline_test).
func TestingSetBridgeCacheDisabled(t *BridgeTask, disabled bool) {
	t.cacheDisabled = disabled
}

func (t *HTTPTask) HelperSetDependencies(config Config, restrictedHTTPClient, unrestrictedHTTPClient *http.Client) {
	t.config = config
	t.httpClient = restrictedHTTPClient
	t.unrestrictedHTTPClient = unrestrictedHTTPClient
}

func (t *ETHCallTask) HelperSetDependencies(legacyChains legacyevm.LegacyChainContainer, config Config, specGasLimit *uint32, jobType string) {
	t.legacyChains = legacyChains
	t.config = config
	t.specGasLimit = specGasLimit
	t.jobType = jobType
}

func (t *ETHTxTask) HelperSetDependencies(legacyChains legacyevm.LegacyChainContainer, keyStore ETHKeyStore, specGasLimit *uint32, jobType string) {
	t.legacyChains = legacyChains
	t.keyStore = keyStore
	t.specGasLimit = specGasLimit
	t.jobType = jobType
}

func (o *orm) Prune(ctx context.Context, pipelineSpecID int32) { o.prune(ctx, o.ds, pipelineSpecID) }
