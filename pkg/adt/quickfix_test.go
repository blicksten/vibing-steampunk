package adt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const quickfixTestXML = `<?xml version="1.0" encoding="UTF-8"?>
<evaluationResults>
  <evaluationResult uri="/sap/bc/adt/quickfixes/proposals/demo1">
    <id>DEMO_FIX_1</id>
    <description>Declare variable LV_DEMO</description>
  </evaluationResult>
  <evaluationResult uri="/sap/bc/adt/quickfixes/proposals/demo2">
    <id>DEMO_FIX_2</id>
    <description>Create method DEMO</description>
  </evaluationResult>
</evaluationResults>`

const quickfixTestObjectURI = "/sap/bc/adt/programs/programs/zdemo/source/main#start=5,10"

func newQuickFixTestClient(t *testing.T, safety SafetyConfig, body string) (*Client, *mockTransportClient) {
	t.Helper()
	mock := &mockTransportClient{
		responses: map[string]*http.Response{
			"/sap/bc/adt/core/discovery": newCSRFResponseCDS(),
			quickfixEndpoint:             newTestResponse(body),
		},
	}
	cfg := NewConfig("https://sap.example.com:44300", "user", "pass")
	cfg.Safety = safety
	transport := NewTransportWithClient(cfg, mock)
	return NewClientWithTransport(cfg, transport), mock
}

// findQuickFixRequest returns the single request sent to the evaluation endpoint.
func findQuickFixRequest(t *testing.T, mock *mockTransportClient) *http.Request {
	t.Helper()
	var found *http.Request
	for _, req := range mock.requests {
		if req.URL.Path == quickfixEndpoint {
			if found != nil {
				t.Fatalf("more than one request to %s", quickfixEndpoint)
			}
			found = req
		}
	}
	if found == nil {
		t.Fatalf("no request to %s", quickfixEndpoint)
	}
	return found
}

func readQuickFixBody(t *testing.T, req *http.Request) string {
	t.Helper()
	if req.Body == nil {
		return ""
	}
	b, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("reading request body: %v", err)
	}
	return string(b)
}

func TestGetQuickFixProposals_Request(t *testing.T) {
	tests := []struct {
		name            string
		source          string
		wantBody        string
		wantContentType string
	}{
		{
			name:            "with source",
			source:          "REPORT zdemo.\nWRITE lv_demo.",
			wantBody:        "REPORT zdemo.\nWRITE lv_demo.",
			wantContentType: "text/plain",
		},
		{
			name:            "without source",
			source:          "",
			wantBody:        "",
			wantContentType: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, mock := newQuickFixTestClient(t, SafetyConfig{}, quickfixTestXML)

			if _, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, tt.source); err != nil {
				t.Fatalf("GetQuickFixProposals failed: %v", err)
			}

			req := findQuickFixRequest(t, mock)
			if req.Method != http.MethodPost {
				t.Errorf("Method = %q, want %q", req.Method, http.MethodPost)
			}
			if req.URL.Path != "/sap/bc/adt/quickfixes/evaluation" {
				t.Errorf("Path = %q, want %q", req.URL.Path, "/sap/bc/adt/quickfixes/evaluation")
			}
			if got := req.URL.Query().Get("uri"); got != quickfixTestObjectURI {
				t.Errorf("uri query = %q, want %q", got, quickfixTestObjectURI)
			}
			if got := req.Header.Get("Content-Type"); got != tt.wantContentType {
				t.Errorf("Content-Type = %q, want %q", got, tt.wantContentType)
			}
			if got := readQuickFixBody(t, req); got != tt.wantBody {
				t.Errorf("Body = %q, want %q", got, tt.wantBody)
			}
		})
	}
}

func TestGetQuickFixProposals_Parse(t *testing.T) {
	client, _ := newQuickFixTestClient(t, SafetyConfig{}, quickfixTestXML)

	result, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, "")
	if err != nil {
		t.Fatalf("GetQuickFixProposals failed: %v", err)
	}

	if result.ObjectURI != quickfixTestObjectURI {
		t.Errorf("ObjectURI = %q, want %q", result.ObjectURI, quickfixTestObjectURI)
	}
	if result.Count != 2 || len(result.Proposals) != 2 {
		t.Fatalf("Count = %d, len(Proposals) = %d, want 2 and 2", result.Count, len(result.Proposals))
	}
	want := []QuickFixProposal{
		{ID: "DEMO_FIX_1", Description: "Declare variable LV_DEMO", URI: "/sap/bc/adt/quickfixes/proposals/demo1"},
		{ID: "DEMO_FIX_2", Description: "Create method DEMO", URI: "/sap/bc/adt/quickfixes/proposals/demo2"},
	}
	for i, w := range want {
		if result.Proposals[i] != w {
			t.Errorf("Proposals[%d] = %+v, want %+v", i, result.Proposals[i], w)
		}
	}
}

func TestGetQuickFixProposals_EmptyIsEmptyList(t *testing.T) {
	client, _ := newQuickFixTestClient(t, SafetyConfig{}, `<evaluationResults/>`)

	result, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, "")
	if err != nil {
		t.Fatalf("GetQuickFixProposals failed: %v", err)
	}
	out, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"proposals":[]`) {
		t.Errorf("JSON = %s, want \"proposals\":[]", out)
	}
	if result.Count != 0 {
		t.Errorf("Count = %d, want 0", result.Count)
	}
}

func TestGetQuickFixProposals_XMLError(t *testing.T) {
	client, _ := newQuickFixTestClient(t, SafetyConfig{}, "<evaluationResults><evaluationResult>")

	result, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, "")
	if err == nil {
		t.Fatalf("expected an XML parse error, got result %+v", result)
	}
	if result != nil {
		t.Errorf("result = %+v, want nil on error", result)
	}
}

func TestGetQuickFixProposals_OpReadRefused(t *testing.T) {
	client, mock := newQuickFixTestClient(t, SafetyConfig{DisallowedOps: "R"}, quickfixTestXML)

	result, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, "REPORT zdemo.")
	if err == nil {
		t.Fatalf("expected an OpRead refusal, got result %+v", result)
	}
	if len(mock.requests) != 0 {
		t.Errorf("sent %d requests, want 0 before the safety check passes", len(mock.requests))
	}
}
