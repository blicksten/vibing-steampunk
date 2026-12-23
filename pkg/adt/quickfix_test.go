package adt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// quickfixTestXML is a reply of SAP_BASIS 750 for a local variable, with a second
// result added that has no description.
const quickfixTestXML = `<?xml version="1.0" encoding="utf-8"?><qf:evaluationResults xmlns:qf="http://www.sap.com/adt/quickfixes"><evaluationResult><adtcore:objectReference adtcore:uri="/sap/bc/adt/quickfixes/proposals/providers/refactoring/quickfixes/qf_rename" adtcore:type="rename_quickfix" adtcore:name="Rename 'num'" adtcore:description="&lt;p&gt;Renames &lt;b&gt;num&lt;/b&gt; and adjusts all occurrences of &lt;b&gt;num&lt;/b&gt; in the current source unit.&lt;/p&gt;&lt;p&gt;If &lt;b&gt;num&lt;/b&gt; is also used in other source units, the rename wizard will be opened.&lt;/p&gt;" xmlns:adtcore="http://www.sap.com/adt/core"/></evaluationResult>
<evaluationResult><adtcore:objectReference adtcore:uri="/sap/bc/adt/quickfixes/proposals/demo2" adtcore:type="demo" adtcore:name="Create method DEMO" xmlns:adtcore="http://www.sap.com/adt/core"/></evaluationResult></qf:evaluationResults>`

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
		{
			Name: "Rename 'num'",
			Description: "<p>Renames <b>num</b> and adjusts all occurrences of <b>num</b> in the current source unit.</p>" +
				"<p>If <b>num</b> is also used in other source units, the rename wizard will be opened.</p>",
			URI: "/sap/bc/adt/quickfixes/proposals/providers/refactoring/quickfixes/qf_rename",
		},
		{Name: "Create method DEMO", URI: "/sap/bc/adt/quickfixes/proposals/demo2"},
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

// A reply that cannot be read is an error, never a list of blank proposals.
func TestGetQuickFixProposals_XMLError(t *testing.T) {
	for name, body := range map[string]string{
		"cut short":    "<evaluationResults><evaluationResult>",
		"no reference": "<evaluationResults><evaluationResult><id>X</id></evaluationResult></evaluationResults>",
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newQuickFixTestClient(t, SafetyConfig{}, body)

			result, err := client.GetQuickFixProposals(context.Background(), quickfixTestObjectURI, "")
			if err == nil {
				t.Fatalf("expected an XML parse error, got result %+v", result)
			}
			if result != nil {
				t.Errorf("result = %+v, want nil on error", result)
			}
		})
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
