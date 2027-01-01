package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// expectedMissingRoutes is a ratchet: it only ever decreases as area
// implementations land, and must reach 0 for full Go/Python parity.
const expectedMissingRoutes = 95

func TestAPIContractShape(t *testing.T) {
	paths := map[string]bool{}
	seen := map[contractRoute]bool{}
	for _, r := range apiContract {
		if seen[r] {
			t.Fatalf("duplicate contract route %s %s", r.Method, r.Path)
		}
		seen[r] = true
		paths[r.Path] = true
	}
	if len(paths) != 111 {
		t.Fatalf("contract has %d distinct paths, want 111", len(paths))
	}
	if len(apiContract) != 116 {
		t.Fatalf("contract has %d method routes, want 116", len(apiContract))
	}
	for _, extra := range []string{"/api/adb/copy", "/api/users/env"} {
		if !paths[extra] {
			t.Fatalf("contract missing Python-only path %s", extra)
		}
	}
}

func TestFrontendPathsCoveredByContract(t *testing.T) {
	b, err := os.ReadFile("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile("['\"`](/api/[A-Za-z0-9/_-]+)")
	contract := map[string]bool{}
	for _, r := range apiContract {
		contract[r.Path] = true
	}
	found := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		found[m[1]] = true
		if !contract[m[1]] {
			t.Errorf("frontend path %s not in API contract", m[1])
		}
	}
	if len(found) != 109 {
		t.Fatalf("frontend uses %d distinct /api paths, want 109", len(found))
	}
	if !strings.Contains(string(b), "FRONTEND_VERSION = '"+WebUIVersion+"'") {
		t.Fatalf("frontend version does not match WebUIVersion %s", WebUIVersion)
	}
}

func TestRegisteredRoutesWithinContract(t *testing.T) {
	app, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	contract := map[contractRoute]bool{}
	for _, r := range apiContract {
		contract[r] = true
	}
	registered := map[contractRoute]bool{}
	for _, r := range app.allRoutes() {
		key := contractRoute{Method: r.Method, Path: r.Path}
		if registered[key] {
			t.Fatalf("duplicate registered route %s %s", r.Method, r.Path)
		}
		registered[key] = true
		if !contract[key] {
			t.Fatalf("registered route %s %s not in contract", r.Method, r.Path)
		}
		if r.Handler == nil {
			t.Fatalf("route %s %s has nil handler", r.Method, r.Path)
		}
	}
	missing := 0
	for _, r := range apiContract {
		if !registered[r] {
			missing++
		}
	}
	if missing != expectedMissingRoutes {
		t.Fatalf("missing %d contract routes, ratchet expects %d (lower the ratchet as areas land)", missing, expectedMissingRoutes)
	}
}

func TestHealthReportsVersion(t *testing.T) {
	app, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1:8888/api/health", nil)
	req.Host = "127.0.0.1:8888"
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["version"] != WebUIVersion || body["ok"] != true || body["authentication"] != "disabled" {
		t.Fatalf("unexpected health body %v", body)
	}
}

func TestUnknownAPIRouteAnswers405WithVersion(t *testing.T) {
	app, err := New(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://127.0.0.1:8888/api/does-not-exist", nil)
	req.Host = "127.0.0.1:8888"
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d, want 405", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["server_version"] != WebUIVersion || body["method"] != "GET" || body["path"] != "/api/does-not-exist" {
		t.Fatalf("unexpected 405 body %v", body)
	}
}

func TestShippedConfigLoads(t *testing.T) {
	cfg, err := LoadConfig("../../ffp/ffp/etc/ffp-webui/config.json")
	if err != nil {
		t.Fatalf("shipped config.json must load in the Go backend: %v", err)
	}
	if cfg.MaxUploadBytes != 536870912 || len(cfg.AllowedRoots) != 1 || cfg.AllowedRoots[0] != "/" {
		t.Fatalf("unexpected shipped config values: %+v", cfg)
	}
}
