package telemetry

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
)

// Registry types the DomainManager deliberately does not route. Every entry is a decision:
// telemetry of this type is dropped and counted, not lost by accident. If a type should be
// routed instead, move it into supportedTelemetryDomains (domain_manager.go).
var droppedTelemetryTypes = []synchronization.TelemetryType{
	// No "functions" Beholder domain exists (see INFOPLAT-19706's mapping table).
	synchronization.OCR2Functions,
	synchronization.FunctionsRequests,
	// Not in the OTI-parity set chip-ingress legacy mode ingests.
	synchronization.LLOAttributedObservation,
	synchronization.LLOReport,
	synchronization.OCR2Threshold,
	synchronization.OCR2S4,
	synchronization.OCR3Rebalancer,
	synchronization.OCR3CCIPBootstrap,
}

// TestTelemetryTypesHaveADeliberateFate is a canary for the type→domain mapping: every
// TelemetryType the synchronization package defines must either be routed by
// supportedTelemetryDomains or listed in droppedTelemetryTypes above. Without this test a
// newly added telemetry type fails silently at runtime — its endpoint is a no-op drop that
// only shows up as a metric. With it, adding a type without deciding its fate fails the PR.
//
// The registry is parsed from the synchronization package's source (not hardcoded here) so
// the check cannot drift: a constant added anywhere in that package is picked up.
func TestTelemetryTypesHaveADeliberateFate(t *testing.T) {
	t.Parallel()

	registry := telemetryTypesFromSource(t, "..", "synchronization")
	require.NotEmpty(t, registry, "found no TelemetryType constants — if the synchronization package moved, update the path in this test")

	supported := make([]string, 0, len(supportedTelemetryDomains))
	for telemType := range supportedTelemetryDomains {
		supported = append(supported, string(telemType))
	}
	dropped := make([]string, 0, len(droppedTelemetryTypes))
	for _, telemType := range droppedTelemetryTypes {
		dropped = append(dropped, string(telemType))
	}

	for _, tt := range dropped {
		require.NotContains(t, supportedTelemetryDomains, tt,
			"%s is both routed and dropped — a contradiction; fix one of the two lists", tt)
	}

	undecided := slices.Clone(registry)
	for _, decided := range append(supported, dropped...) {
		undecided = removeString(undecided, decided)
	}
	require.Empty(t, undecided,
		"telemetry types with no decided fate — route them in supportedTelemetryDomains or list them in droppedTelemetryTypes: %v", undecided)

	stale := append(slices.Clone(supported), dropped...)
	for _, r := range registry {
		stale = removeString(stale, r)
	}
	require.Empty(t, stale,
		"listed types that no longer exist in the registry — remove them: %v", stale)
}

// telemetryTypesFromSource parses every non-test Go file in <dir>/<pkg> and returns the
// string values of all constants typed TelemetryType.
func telemetryTypesFromSource(t *testing.T, dir, pkg string) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(dir, pkg, "*.go"))
	require.NoError(t, err)

	fset := token.NewFileSet()
	var found []string
	for _, file := range files {
		if filepath.Base(file) == "doc.go" {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		parsed, err := parser.ParseFile(fset, file, src, 0)
		require.NoError(t, err, "parsing %s — if the package moved, update the path in this test", file)

		ast.Inspect(parsed, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			ident, ok := spec.Type.(*ast.Ident)
			if !ok || ident.Name != "TelemetryType" {
				return true
			}
			for i, name := range spec.Names {
				if i < len(spec.Values) {
					if lit, ok := spec.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							found = append(found, v)
						}
					}
				} else {
					t.Logf("constant %s has no string literal value; add it manually to this test", name.Name)
				}
			}
			return true
		})
	}
	return found
}

func removeString(xs []string, x string) []string {
	if i := slices.Index(xs, x); i >= 0 {
		return slices.Delete(xs, i, i+1)
	}
	return xs
}
