package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// readOnlyHint is true for exactly the reads agreed with the gateway, and each
// of them is classified READ.
func TestReadOnlyHintOnTheAgreedReadsOnly(t *testing.T) {
	want := []string{"CompareVersions", "GetPackage", "GetRevisionSource", "GetRevisions", "GetSource", "GetStructure",
		"GetTable", "GetTableContents", "GetTransport", "RunQuery", "SearchObject"}
	s := NewServer(&Config{BaseURL: "http://127.0.0.1:1", Username: "u", Password: "p", Client: "001", Mode: "expert", EnableTransports: true})
	raw := s.mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Result struct {
			Tools []mcp.Tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tool := range list.Result.Tools {
		if h := tool.Annotations.ReadOnlyHint; h != nil && *h {
			got = append(got, tool.Name)
			if readOnlyClasses["tool "+tool.Name] != clsRead {
				t.Errorf("%s is not classified READ", tool.Name)
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("readOnlyHint is true for\n %v\nwant\n %v", got, want)
	}
}
