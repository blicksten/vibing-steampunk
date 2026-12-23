package adt

import (
	"strings"
	"testing"
)

func TestInactivePartsOf(t *testing.T) {
	recs := []InactiveObjectRecord{
		{Object: &InactiveObject{URI: "/sap/bc/adt/functions/groups/zdemo", Name: "ZDEMO", User: "DEV"}},
		{Object: &InactiveObject{URI: "/sap/bc/adt/functions/groups/zdemo/includes/lzdemotop", Name: "LZDEMOTOP", User: "DEV"}},
		{Object: &InactiveObject{URI: "/sap/bc/adt/functions/groups/zdemo/includes/lzdemof01", Name: "LZDEMOF01", User: "OTHER"}},
		{Object: &InactiveObject{URI: "/sap/bc/adt/functions/groups/zdemo2/includes/lzdemo2top", Name: "LZDEMO2TOP", User: "DEV"}},
		{Object: &InactiveObject{URI: "/sap/bc/adt/functions/groups/zdemo/includes/lzdemof02", Name: "LZDEMOF02", User: "DEV", Deleted: true}},
	}
	parts := inactivePartsOf("/sap/bc/adt/functions/groups/ZDEMO", "dev", recs)
	if len(parts) != 1 || parts[0].Name != "LZDEMOTOP" {
		t.Errorf("parts %+v: only the caller's own, live part below the group, not the group itself, not ZDEMO2", parts)
	}
	if !objectInactive("/sap/bc/adt/functions/groups/ZDEMO/source/main", recs) {
		t.Error("the group itself is inactive")
	}
	if objectInactive("/sap/bc/adt/functions/groups/zother", recs) {
		t.Error("an object not in the list is not inactive")
	}
}

// The first entry of a transportable package's answer is the request itself:
// an empty <ioc:object/> beside a filled <ioc:transport>. It names nothing.
func TestParseActivationResultSkipsRequestEntry(t *testing.T) {
	const requestEntry = `<ioc:entry><ioc:object/><ioc:transport><ioc:ref adtcore:uri="/sap/bc/adt/cts/transportrequests/TR-EXAMPLE" adtcore:name="TR-EXAMPLE"/></ioc:transport></ioc:entry>`
	const classEntry = `<ioc:entry><ioc:object><ioc:ref adtcore:uri="/sap/bc/adt/oo/classes/zcl_demo" adtcore:type="CLAS/OC" adtcore:name="ZCL_DEMO"/></ioc:object></ioc:entry>`
	wrap := func(entries string) []byte {
		return []byte(`<?xml version="1.0" encoding="utf-8"?><ioc:inactiveObjects xmlns:ioc="http://www.sap.com/abapxml/inactiveCtsObjects" xmlns:adtcore="http://www.sap.com/adt/core">` + entries + `</ioc:inactiveObjects>`)
	}

	res, err := parseActivationResult(wrap(requestEntry + classEntry))
	if err != nil {
		t.Fatalf("parseActivationResult: %v", err)
	}
	if res.Success || len(res.Inactive) != 1 || res.Inactive[0].Name != "ZCL_DEMO" {
		t.Errorf("request and class: Success=%v inactive=%+v, want a refusal naming ZCL_DEMO only", res.Success, res.Inactive)
	}

	res, err = parseActivationResult(wrap(requestEntry))
	if err != nil {
		t.Fatalf("parseActivationResult: %v", err)
	}
	if res.Success || len(res.Inactive) != 0 {
		t.Errorf("request alone: Success=%v inactive=%+v, want a refusal with no entries", res.Success, res.Inactive)
	}
}

func TestRefusedWithoutReasonAndProblemLines(t *testing.T) {
	if !refusedWithoutReason(&ActivationResult{}) {
		t.Error("an empty refusal")
	}
	if refusedWithoutReason(&ActivationResult{Success: true}) ||
		refusedWithoutReason(&ActivationResult{Messages: []ActivationResultMessage{{Type: "E"}}}) {
		t.Error("a success or a refusal with a message is not without reason")
	}
	r := &ActivationResult{Inactive: []InactiveObject{{Name: "LZDEMOTOP", URI: "/x/lzdemotop"}}}
	if got := strings.Join(r.ProblemLines(), ";"); !strings.Contains(got, "still inactive: LZDEMOTOP") {
		t.Errorf("problem lines %q", got)
	}
}
