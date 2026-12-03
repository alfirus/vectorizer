// OpenAPI route-parity test (P2-4 contract).
//
// Fails CI when the Fiber route table (buildApp in app.go; main.go only
// wires deps) drifts from docs/openapi.yaml — in either direction:
//   - a route exists in code but has no path entry in the spec, or
//   - a spec path has no matching route in code (stale doc).
//
// Stdlib only (no yaml dependency): the spec keeps one path per line as
// `  /some/{param}:` under `paths:`, which this test scans textually.
// Run: go test -run TestOpenAPIRouteParity .
package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

var (
	specPathRe  = regexp.MustCompile(`(?m)^  (/[A-Za-z0-9_{}/.~-]*):\s*$`)
	routeRe     = regexp.MustCompile(`\b(api|brain)\.(Get|Post|Put|Delete|Patch|Head|Options)\("([^"]+)"`)
	fiberParam  = regexp.MustCompile(`:([A-Za-z0-9_]+)`)
	operationID = "operationId:"
)

func fiberToOpenAPI(route string) string {
	return fiberParam.ReplaceAllString(route, "{$1}")
}

func TestOpenAPIRouteParity(t *testing.T) {
	specBytes, err := os.ReadFile("docs/openapi.yaml")
	if err != nil {
		t.Fatalf("read docs/openapi.yaml: %v (run from repo root)", err)
	}
	spec := string(specBytes)

	// Spec paths: only the block between `paths:` and `components:`.
	pathsIdx := strings.Index(spec, "\npaths:")
	compIdx := strings.Index(spec, "\ncomponents:")
	if pathsIdx < 0 || compIdx < 0 || compIdx < pathsIdx {
		t.Fatalf("openapi.yaml must contain top-level paths: and components: sections")
	}
	pathsBlock := spec[pathsIdx:compIdx]
	specPaths := map[string]bool{}
	for _, m := range specPathRe.FindAllStringSubmatch(pathsBlock, -1) {
		specPaths[m[1]] = true
	}
	if len(specPaths) == 0 {
		t.Fatalf("no paths parsed from docs/openapi.yaml — check indentation (two spaces)")
	}
	if n := strings.Count(pathsBlock, operationID); n < len(specPaths) {
		t.Errorf("only %d operationIds for %d paths — every path needs an operationId", n, len(specPaths))
	}

	mainBytes, err := os.ReadFile("app.go")
	if err != nil {
		t.Fatalf("read app.go: %v (run from repo root)", err)
	}
	codeRoutes := map[string]map[string]bool{}
	for _, m := range routeRe.FindAllStringSubmatch(string(mainBytes), -1) {
		group, route := m[1], fiberToOpenAPI(m[3])
		if group == "brain" {
			route = "/brain" + route
		}
		if codeRoutes[route] == nil {
			codeRoutes[route] = map[string]bool{}
		}
		codeRoutes[route][m[2]] = true
	}
	if len(codeRoutes) == 0 {
		t.Fatalf("no routes parsed from app.go — route table format changed, update routeRe")
	}

	var missing, stale []string
	for r := range codeRoutes {
		if !specPaths[r] {
			missing = append(missing, r)
		}
	}
	for p := range specPaths {
		if codeRoutes[p] == nil {
			stale = append(stale, p)
		}
	}
	if len(missing) > 0 {
		t.Errorf("routes in app.go missing from docs/openapi.yaml:\n  %s", strings.Join(missing, "\n  "))
	}
	if len(stale) > 0 {
		t.Errorf("spec paths with no route in app.go (stale docs):\n  %s", strings.Join(stale, "\n  "))
	}
	if len(missing) == 0 && len(stale) == 0 {
		fmt.Printf("openapi parity OK: %d paths <-> %d routes\n", len(specPaths), len(codeRoutes))
	}
}
