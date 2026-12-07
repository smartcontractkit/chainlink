package telemetry

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

	registry, err := telemetryTypesFromSource("..", "synchronization")
	require.NoError(t, err)
	require.NotEmpty(t, registry, "found no TelemetryType constants — if the synchronization package moved, update the path in this test")

	supported := make([]string, 0, len(supportedTelemetryDomains))
	for telemType := range supportedTelemetryDomains {
		supported = append(supported, string(telemType))
	}
	dropped := make([]string, 0, len(droppedTelemetryTypes))
	for _, telemType := range droppedTelemetryTypes {
		dropped = append(dropped, string(telemType))
	}

	for _, tt := range droppedTelemetryTypes {
		_, routed := supportedTelemetryDomains[tt]
		require.False(t, routed, "%s is both routed and dropped — a contradiction; fix one of the two lists", tt)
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
func telemetryTypesFromSource(dir, pkg string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, pkg, "*.go"))
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	var found []string
	for _, file := range files {
		base := filepath.Base(file)
		if strings.HasSuffix(base, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		parsed, err := parser.ParseFile(fset, file, src, 0)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", file, err)
		}

		for _, declaration := range parsed.Decls {
			gen, ok := declaration.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			var previousType ast.Expr
			var previousValues []ast.Expr
			for _, rawSpec := range gen.Specs {
				spec, ok := rawSpec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				typ, values := spec.Type, spec.Values
				if len(values) == 0 && previousValues != nil {
					values = previousValues
					if typ == nil {
						typ = previousType
					}
				}
				if len(values) == 0 {
					continue
				}
				if len(values) != len(spec.Names) {
					if ident, ok := typ.(*ast.Ident); ok && ident.Name == "TelemetryType" {
						return nil, fmt.Errorf("TelemetryType constants must have explicit string literal values: %v", spec.Names)
					}
					previousType, previousValues = typ, values
					continue
				}
				for i, name := range spec.Names {
					rawValue := values[i]
					typed := false
					if ident, ok := typ.(*ast.Ident); ok && ident.Name == "TelemetryType" {
						typed = true
					} else if typ == nil {
						call, ok := rawValue.(*ast.CallExpr)
						if !ok {
							continue
						}
						ident, ok := call.Fun.(*ast.Ident)
						if !ok || ident.Name != "TelemetryType" || len(call.Args) != 1 {
							continue
						}
						rawValue, typed = call.Args[0], true
					}
					if !typed {
						continue
					}
					lit, ok := rawValue.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return nil, fmt.Errorf("constant %s must have a string literal value so the canary cannot silently skip it", name.Name)
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						return nil, fmt.Errorf("constant %s has an invalid string literal: %w", name.Name, err)
					}
					found = append(found, value)
				}
				previousType, previousValues = typ, values
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

func TestTelemetryTypesFromSourceSkipsTestsAndLocalVars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "synchronization")
	writeTelemetryTypeSource(t, pkgDir, "common.go", `package synchronization
type TelemetryType string
const (
	A TelemetryType = "a"
	B TelemetryType = "b"
)
func f() {
	var local TelemetryType = "local"
	_ = local
}
`)
	writeTelemetryTypeSource(t, pkgDir, "common_test.go", `package synchronization
const TestOnly TelemetryType = "test-only"
`)

	got, err := telemetryTypesFromSource(dir, "synchronization")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, got)
}

func TestTelemetryTypesFromSourceIncludesConversionsInheritedAndDoc(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "synchronization")
	writeTelemetryTypeSource(t, pkgDir, "common.go", `package synchronization
const Converted = TelemetryType("converted")
const (
	First TelemetryType = "first"
	Second
)
const (
	Untyped = "inherited"
	Explicit TelemetryType
)
`)
	writeTelemetryTypeSource(t, pkgDir, "doc.go", `package synchronization
const Documented TelemetryType = "documented"
`)

	got, err := telemetryTypesFromSource(dir, "synchronization")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"converted", "first", "documented", "inherited"}, got)
}

func TestTelemetryTypesFromSourceDeduplicatesAliases(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "synchronization")
	writeTelemetryTypeSource(t, pkgDir, "common.go", `package synchronization
const (
	A TelemetryType = "a"
	B TelemetryType = "a"
)
`)

	got, err := telemetryTypesFromSource(dir, "synchronization")
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, got)
}

func TestTelemetryTypesFromSourceRejectsNonLiteralConstants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "synchronization")
	writeTelemetryTypeSource(t, pkgDir, "common.go", `package synchronization
const Alias TelemetryType = ExistingType
`)

	_, err := telemetryTypesFromSource(dir, "synchronization")
	require.ErrorContains(t, err, "constant Alias must have a string literal value")
}

func writeTelemetryTypeSource(t *testing.T, dir, name, contents string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600))
}

func removeString(xs []string, x string) []string {
	if i := slices.Index(xs, x); i >= 0 {
		return slices.Delete(xs, i, i+1)
	}
	return xs
}
