package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestManagementStaticSecurityHeaders(t *testing.T) {
	response := staticResponse("/settings", false)
	if response.StatusCode != 200 {
		t.Fatalf("status = %d", response.StatusCode)
	}
	csp := response.Headers.Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'self'") || strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("unexpected CSP: %q", csp)
	}
	if response.Headers.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("missing frame protection: %v", response.Headers)
	}
}

func TestFeatureHeaderNamesUseHTTPTokens(t *testing.T) {
	for _, name := range []string{`X-Stainless-A\B`, "X-Stainless-A B", "X-Stainless-A\rB", "X-Stainless-A\x7fB"} {
		if _, err := filterHeaderValues("claude", http.Header{name: {"value"}}); err == nil {
			t.Fatalf("accepted invalid header name %q", name)
		}
	}
	for _, name := range []string{"X-Stainless-A~B", "X-Stainless-A`B", "X-Stainless-A|B"} {
		if _, err := filterHeaderValues("claude", http.Header{name: {"value"}}); err != nil {
			t.Fatalf("rejected valid header name %q: %v", name, err)
		}
	}
}
