package pkg

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	chainselectors "github.com/smartcontractkit/chain-selectors"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	valuespb "github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"
)

// Chain capabilities (EVM, Aptos, Stellar, Solana) launch from the offchain capabilities registry payload
// delivered by CapabilitiesRegistryJob. The checks below are for the author of that payload to run
// before delivery; they are not applied by ResolveJob so existing callers keep their behavior, and
// they never touch onchain data. They only parse the payload strictly; the node's structural
// validation (globalconfig.Validate in core) is not imported here, to keep chainlink/v2 out of
// this package's dependencies. Run the caller's own structural validation alongside them.

const solanaFamily = "solana"

// chainCapabilityIDPattern matches the registry launch chain capability IDs, for example
// "evm:ChainSelector:3379446385462418246@1.0.0". The groups are the family and the chain selector.
var chainCapabilityIDPattern = regexp.MustCompile(`^(evm|aptos|stellar|solana):ChainSelector:([0-9]+)@[^@\s]+$`)

// chainFamilyPrefixes are the families whose entries are checked. Entries of other capabilities are not.
var chainFamilyPrefixes = []string{"evm:", "aptos:", "stellar:", "solana:"}

// requiredChainSpecConfigKeys are the spec_config keys every chain capability needs to launch from
// the registry alone: the chain, the network and the CRE forwarder it writes reports to.
var requiredChainSpecConfigKeys = []string{"chainId", "network", "creForwarderAddress"}

// solanaRequiredSpecConfigKey is the CRE forwarder state account, which Solana needs besides the program
// address (creForwarderAddress). solanaPerNodeSpecConfigKey is per node: the node fills it from its own
// Solana key at launch, so a shared value in the payload would point every node at one account.
const (
	solanaRequiredSpecConfigKey = "creForwarderState"
	solanaPerNodeSpecConfigKey  = "transmitter"
)

func isChainFamilyID(capID string) bool {
	for _, prefix := range chainFamilyPrefixes {
		if strings.HasPrefix(capID, prefix) {
			return true
		}
	}
	return false
}

// ValidateChainCapabilityEntries checks the chain capability entries of an offchain capabilities
// registry payload (proto-JSON). For every evm:/aptos:/stellar:/solana: capability in every DON it
// requires:
//   - a well-formed capability ID,
//   - localOnly not true: the onchain value is false, and the payload must match it. Omitted means
//     false (protojson drops false when it marshals), so an explicit "localOnly": false is not
//     required,
//   - a spec_config with chainId, network and creForwarderAddress; for solana: also creForwarderState,
//     and no transmitter (per node),
//   - chainId and network matching the capability ID.
//
// Entries of other capabilities are not checked. All problems are reported together.
func ValidateChainCapabilityEntries(raw string) error {
	reg, err := parsePayload(raw)
	if err != nil {
		return err
	}

	var problems []error
	for _, donName := range slices.Sorted(maps.Keys(reg.GetDons())) {
		don := reg.GetDons()[donName]
		for _, capID := range slices.Sorted(maps.Keys(don.GetCapabilities())) {
			if !isChainFamilyID(capID) {
				continue
			}
			where := fmt.Sprintf("dons[%q].capabilities[%q]", donName, capID)
			match := chainCapabilityIDPattern.FindStringSubmatch(capID)
			if match == nil {
				problems = append(problems, fmt.Errorf("%s: malformed chain capability ID, want <evm|aptos|stellar|solana>:ChainSelector:<n>@<version>", where))
				continue
			}
			capCfg := don.GetCapabilities()[capID]
			if capCfg.GetLocalOnly() {
				problems = append(problems, fmt.Errorf("%s: localOnly must be false to match the onchain value", where))
			}
			fields := capCfg.GetSpecConfig().GetFields()
			for _, key := range requiredChainSpecConfigKeys {
				if _, ok := fields[key]; !ok {
					problems = append(problems, fmt.Errorf("%s: spec_config is missing %q", where, key))
				}
			}
			if match[1] == solanaFamily {
				if _, ok := fields[solanaRequiredSpecConfigKey]; !ok {
					problems = append(problems, fmt.Errorf("%s: spec_config is missing %q", where, solanaRequiredSpecConfigKey))
				}
				if _, ok := fields[solanaPerNodeSpecConfigKey]; ok {
					problems = append(problems, fmt.Errorf("%s: spec_config must not set %q: it is per node and the node fills it from its Solana key", where, solanaPerNodeSpecConfigKey))
				}
			}
			problems = append(problems, checkChainIdentity(where, match[1], match[2], fields)...)
		}
	}
	return errors.Join(problems...)
}

// checkChainIdentity checks the chainId and network of a spec_config, when present, against the capability ID.
// A chain selector the chain-selectors library does not know is not checked.
func checkChainIdentity(where, family, selector string, fields map[string]*valuespb.Value) []error {
	var problems []error
	if v, ok := fields["network"]; ok {
		if got := specScalar(v); got != family {
			problems = append(problems, fmt.Errorf("%s: spec_config network %q does not match the capability ID (want %q)", where, got, family))
		}
	}
	if v, ok := fields["chainId"]; ok {
		if err := checkChainIDType(where, family, v); err != nil {
			return append(problems, err)
		}
		sel, err := strconv.ParseUint(selector, 10, 64)
		if err != nil {
			return problems
		}
		want, known := chainIDForSelector(family, sel)
		if got := specScalar(v); known && got != want {
			problems = append(problems, fmt.Errorf("%s: spec_config chainId %q does not match the capability ID (want %q)", where, got, want))
		}
	}
	return problems
}

// checkChainIDType checks how a chainId is encoded. The node decodes it by family: EVM into a uint64 (a
// JSON number, so int64Value) and the others into a string. A wrong encoding makes the node derive an
// empty capability ID, so the capability launches without its per-node fills.
func checkChainIDType(where, family string, v *valuespb.Value) error {
	_, isInt := v.GetValue().(*valuespb.Value_Int64Value)
	_, isString := v.GetValue().(*valuespb.Value_StringValue)

	switch {
	case family == "evm" && !isInt:
		return fmt.Errorf("%s: spec_config chainId must be a number (int64Value) for evm, as the node decodes it into a uint64", where)
	case family != "evm" && !isString:
		return fmt.Errorf("%s: spec_config chainId must be a string (stringValue) for %s", where, family)
	}

	return nil
}

// chainIDForSelector returns the chain ID of a chain selector of the given family.
func chainIDForSelector(family string, selector uint64) (string, bool) {
	switch family {
	case "evm":
		id, err := chainselectors.GetChainIDFromSelector(selector)
		return id, err == nil
	case "aptos":
		for id, sel := range chainselectors.AptosChainIdToChainSelector() {
			if sel == selector {
				return strconv.FormatUint(id, 10), true
			}
		}
	case "stellar":
		for id, sel := range chainselectors.StellarChainIdToChainSelector() {
			if sel == selector {
				return id, true
			}
		}
	case solanaFamily:
		for id, sel := range chainselectors.SolanaChainIdToChainSelector() {
			if sel == selector {
				return id, true
			}
		}
	}
	return "", false
}

// specScalar renders a string or integer spec_config value, so a numeric chainId compares with the
// string the selector tables hold. Other kinds render empty.
func specScalar(v *valuespb.Value) string {
	switch v.GetValue().(type) {
	case *valuespb.Value_StringValue:
		return v.GetStringValue()
	case *valuespb.Value_Int64Value:
		return strconv.FormatInt(v.GetInt64Value(), 10)
	default:
		return ""
	}
}

// parsePayload strictly decodes a payload: an unknown field is an error, as on the node.
func parsePayload(raw string) (*capabilitiespb.OffchainCapabilitiesRegistry, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("offchain config: empty payload")
	}
	var reg capabilitiespb.OffchainCapabilitiesRegistry
	if err := protojson.Unmarshal([]byte(raw), &reg); err != nil {
		return nil, fmt.Errorf("offchain config: invalid payload: %w", err)
	}
	return &reg, nil
}

// BuildCapabilitiesRegistryPayload assembles the proto-JSON offchain capabilities registry payload
// (what CapabilitiesRegistryJob.OffchainConfig carries) from DON name -> capability ID -> config. DON
// names are the onchain DON names. Versions must strictly increase for an environment; the caller owns
// that. Chain capability entries are checked with ValidateChainCapabilityEntries, so a malformed one
// fails here rather than on the nodes. The payload is marshalled with the same plain protojson the CLD
// compiler uses.
func BuildCapabilitiesRegistryPayload(domain, env string, version uint64, dons map[string]map[string]*capabilitiespb.CapabilityConfig) (string, error) {
	reg := &capabilitiespb.OffchainCapabilitiesRegistry{
		Domain:  domain,
		Env:     env,
		Version: version,
		Dons:    make(map[string]*capabilitiespb.DONConfig, len(dons)),
	}
	for donName, caps := range dons {
		reg.Dons[donName] = &capabilitiespb.DONConfig{Capabilities: caps}
	}

	out, err := protojson.Marshal(reg)
	if err != nil {
		return "", fmt.Errorf("failed to marshal offchain capabilities registry: %w", err)
	}
	if err = ValidateChainCapabilityEntries(string(out)); err != nil {
		return "", err
	}
	return string(out), nil
}
