package httpapi

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"core-banking-ledger-engine/internal/ledger"
)

const specPath = "../../api/openapi.yaml"

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse spec: %v", err)
	}
	return spec
}

// operations returns every "METHOD /path" in the spec, with its operation object.
func operations(t *testing.T, spec map[string]any) map[string]map[string]any {
	t.Helper()
	paths, ok := spec["paths"].(map[string]any)
	if !ok {
		t.Fatal("spec has no paths")
	}
	out := map[string]map[string]any{}
	for path, item := range paths {
		for method, op := range item.(map[string]any) {
			switch method {
			case "get", "post", "put", "patch", "delete":
				out[strings.ToUpper(method)+" "+path] = op.(map[string]any)
			}
		}
	}
	return out
}

// TestSpecRoutesMatchRegisteredRoutes: the specification and the server list exactly the same operations. Adding
// a route to one without the other fails this test.
func TestSpecRoutesMatchRegisteredRoutes(t *testing.T) {
	ops := operations(t, loadSpec(t))
	registered := map[string]bool{}
	for _, p := range Patterns() {
		registered[p] = true
	}
	for p := range registered {
		if _, ok := ops[p]; !ok {
			t.Errorf("route %q is registered but missing from api/openapi.yaml", p)
		}
	}
	for p := range ops {
		if !registered[p] {
			t.Errorf("operation %q is in api/openapi.yaml but not registered", p)
		}
	}
	if len(registered) == 0 {
		t.Fatal("no routes registered")
	}
}

// refsOf returns the $ref targets of an operation's parameters.
func refsOf(op map[string]any) map[string]bool {
	out := map[string]bool{}
	params, _ := op["parameters"].([]any)
	for _, p := range params {
		if m, ok := p.(map[string]any); ok {
			if ref, ok := m["$ref"].(string); ok {
				out[ref] = true
			}
		}
	}
	return out
}

// TestSpecMoneyRoutesRequireIdempotencyKey: exactly the money-moving routes declare the Idempotency-Key header, and
// every /api/v1 operation declares X-Request-ID.
func TestSpecMoneyRoutesRequireIdempotencyKey(t *testing.T) {
	money := map[string]bool{
		"POST /api/v1/accounts/{account_id}/deposits":          true,
		"POST /api/v1/accounts/{account_id}/withdrawals":       true,
		"POST /api/v1/transfers":                               true,
		"POST /api/v1/transactions/{transaction_id}/reversals": true,
	}
	for name, op := range operations(t, loadSpec(t)) {
		refs := refsOf(op)
		hasKey := refs["#/components/parameters/IdempotencyKey"]
		if money[name] && !hasKey {
			t.Errorf("%s must declare the Idempotency-Key header", name)
		}
		if !money[name] && hasKey {
			t.Errorf("%s declares Idempotency-Key but is not a money route", name)
		}
		if strings.Contains(name, "/api/v1/") && !refs["#/components/parameters/RequestId"] {
			t.Errorf("%s must declare the X-Request-ID header", name)
		}
		if money[name] {
			resp, _ := op["responses"].(map[string]any)
			created, _ := resp["201"].(map[string]any)
			if created["$ref"] != "#/components/responses/Posted" {
				t.Errorf("%s: 201 must be the Posted response, which documents Idempotent-Replayed", name)
			}
		}
	}
}

var codeLiteral = []*regexp.Regexp{
	regexp.MustCompile(`newErr\([^"\n]*"([A-Z][A-Z_]+)"`),
	regexp.MustCompile(`writeError\([^"\n]*"([A-Z][A-Z_]+)"`),
	regexp.MustCompile(`Code:\s*"([A-Z][A-Z_]+)"`),
}

// codesInSource collects every error code the service and HTTP layers can emit, from string literals at the call
// sites that produce errors, plus the codes mapped from database rejections.
func codesInSource(t *testing.T) map[string]bool {
	t.Helper()
	codes := map[string]bool{}
	for _, c := range ledger.APICodes() {
		codes[c] = true
	}
	for _, dir := range []string{".", "../service"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, re := range codeLiteral {
				for _, m := range re.FindAllStringSubmatch(string(src), -1) {
					codes[m[1]] = true
				}
			}
		}
	}
	return codes
}

// TestSpecErrorCodesMatchCode: the ErrorCode enum documents every code the server can emit, and no code that it
// cannot. Both directions matter: a missing code misleads clients, and a stale one promises behaviour that is gone.
func TestSpecErrorCodesMatchCode(t *testing.T) {
	spec := loadSpec(t)
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	enum := schemas["ErrorCode"].(map[string]any)["enum"].([]any)
	documented := map[string]bool{}
	for _, v := range enum {
		documented[v.(string)] = true
	}
	inCode := codesInSource(t)

	var missing, stale []string
	for c := range inCode {
		if !documented[c] {
			missing = append(missing, c)
		}
	}
	for c := range documented {
		if !inCode[c] {
			stale = append(stale, c)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	if len(missing) > 0 {
		t.Errorf("codes the server emits but the spec does not document: %v", missing)
	}
	if len(stale) > 0 {
		t.Errorf("codes the spec documents but the server never emits: %v", stale)
	}
}
