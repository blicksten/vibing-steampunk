package adt

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
)

// quickfixEndpoint is the ADT quick fix evaluation resource.
const quickfixEndpoint = "/sap/bc/adt/quickfixes/evaluation"

// QuickFixProposal is a single fix suggestion from the ADT quickfix API: the
// attributes of the adtcore:objectReference in one evaluationResult.
type QuickFixProposal struct {
	Name        string `xml:"name,attr" json:"name"`
	Description string `xml:"description,attr" json:"description"`
	URI         string `xml:"uri,attr" json:"uri"`
}

// QuickFixEvaluation is the response from /quickfixes/evaluation.
type QuickFixEvaluation struct {
	XMLName xml.Name `xml:"evaluationResults"`
	Results []struct {
		Proposal QuickFixProposal `xml:"objectReference"`
	} `xml:"evaluationResult"`
}

// QuickFixResult wraps the evaluation response for JSON output.
type QuickFixResult struct {
	ObjectURI string             `json:"objectUri"`
	Proposals []QuickFixProposal `json:"proposals"`
	Count     int                `json:"count"`
}

// GetQuickFixProposals returns the quick fix suggestions at a position.
// objectURI is passed as-is in the uri query, including any #start=line,col
// fragment. When source is non-empty it is sent as text/plain; otherwise the
// request has no body.
func (c *Client) GetQuickFixProposals(ctx context.Context, objectURI string, source string) (*QuickFixResult, error) {
	if err := c.checkSafety(OpRead, "GetQuickFixProposals"); err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("uri", objectURI)

	var body []byte
	var contentType string
	if source != "" {
		body = []byte(source)
		contentType = "text/plain"
	}

	resp, err := c.transport.Request(ctx, quickfixEndpoint, &RequestOptions{
		Method:      http.MethodPost,
		Query:       q,
		Body:        body,
		ContentType: contentType,
		Accept:      "application/*",
	})
	if err != nil {
		return nil, fmt.Errorf("quickfix evaluation failed: %w", err)
	}

	var eval QuickFixEvaluation
	if err := xml.Unmarshal(resp.Body, &eval); err != nil {
		return nil, fmt.Errorf("parsing quickfix evaluation: %w", err)
	}

	proposals := make([]QuickFixProposal, 0, len(eval.Results))
	for _, r := range eval.Results {
		if r.Proposal.URI == "" {
			return nil, fmt.Errorf("parsing quickfix evaluation: a proposal has no objectReference with a uri")
		}
		proposals = append(proposals, r.Proposal)
	}

	return &QuickFixResult{
		ObjectURI: objectURI,
		Proposals: proposals,
		Count:     len(proposals),
	}, nil
}
