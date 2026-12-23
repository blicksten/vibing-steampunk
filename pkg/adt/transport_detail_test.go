package adt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// organizerTree is the shape some systems send for a single-request GET: the
// user's whole organizer tree, with no type or status on the request and no
// tm:all_objects.
const organizerTree = `<?xml version="1.0" encoding="utf-8"?>
<tm:root xmlns:tm="http://www.sap.com/cts/adt/tm">
  <tm:workbench>
    <tm:modifiable>
      <tm:request tm:number="TR-OTHER" tm:owner="TESTUSER" tm:desc="Other request" tm:status="" tm:uri="/sap/bc/adt/cts/transportrequests/TR-OTHER">
        <tm:task tm:number="TR-OTHER-T" tm:owner="TESTUSER" tm:desc="Other task">
          <tm:abap_object tm:pgmid="R3TR" tm:type="PROG" tm:name="ZDEMO_OTHER" tm:wbtype="PROG/P" tm:obj_info="Program"/>
        </tm:task>
      </tm:request>
      <tm:request tm:number="TR-EXAMPLE" tm:owner="TESTUSER" tm:desc="Demo request" tm:uri="/sap/bc/adt/cts/transportrequests/TR-EXAMPLE">
        <tm:task tm:number="TR-EXAMPLE-T" tm:owner="TESTUSER" tm:desc="Demo task">
          <tm:abap_object tm:pgmid="R3TR" tm:type="CLAS" tm:name="ZCL_DEMO_ONE" tm:wbtype="CLAS/OC" tm:obj_info="Class" tm:position="1"/>
          <tm:abap_object tm:pgmid="R3TR" tm:type="PROG" tm:name="ZDEMO_TWO" tm:wbtype="PROG/P" tm:obj_info="Program" tm:position="2"/>
        </tm:task>
      </tm:request>
    </tm:modifiable>
  </tm:workbench>
</tm:root>`

// organizerTreeSingle holds one request only, and it is not the asked one.
const organizerTreeSingle = `<?xml version="1.0" encoding="utf-8"?>
<tm:root xmlns:tm="http://www.sap.com/cts/adt/tm">
  <tm:workbench>
    <tm:modifiable>
      <tm:request tm:number="TR-OTHER" tm:owner="TESTUSER" tm:desc="Other request">
        <tm:task tm:number="TR-OTHER-T" tm:owner="TESTUSER" tm:desc="Other task"/>
      </tm:request>
    </tm:modifiable>
  </tm:workbench>
</tm:root>`

// organizerTreeTarget has a tm:target level above the bucket.
const organizerTreeTarget = `<?xml version="1.0" encoding="utf-8"?>
<tm:root xmlns:tm="http://www.sap.com/cts/adt/tm">
  <tm:workbench>
    <tm:target tm:name="TARGET1" tm:desc="Demo target">
      <tm:modifiable>
        <tm:request tm:number="TR-EXAMPLE" tm:owner="TESTUSER" tm:desc="Demo request">
          <tm:task tm:number="TR-EXAMPLE-T" tm:owner="TESTUSER" tm:desc="Demo task"/>
        </tm:request>
      </tm:modifiable>
    </tm:target>
  </tm:workbench>
</tm:root>`

// directRequest is the shape that puts tm:request straight under tm:root.
const directRequest = `<?xml version="1.0" encoding="utf-8"?>
<tm:root xmlns:tm="http://www.sap.com/cts/adt/tm">
  <tm:request tm:number="TR-EXAMPLE" tm:owner="TESTUSER" tm:desc="Demo request" tm:type="K" tm:status="D" tm:status_text="Modifiable" tm:target="TARGET1" tm:target_desc="Demo target" tm:source_client="100">
    <tm:task tm:number="TR-EXAMPLE-T" tm:parent="TR-EXAMPLE" tm:owner="TESTUSER" tm:desc="Demo task" tm:type="S" tm:status="D" tm:status_text="Modifiable">
      <tm:abap_object tm:pgmid="R3TR" tm:type="CLAS" tm:name="ZCL_DEMO_ONE" tm:wbtype="CLAS/OC" tm:obj_info="Class" tm:position="1"/>
    </tm:task>
    <tm:all_objects>
      <tm:abap_object tm:pgmid="R3TR" tm:type="CLAS" tm:name="ZCL_DEMO_ONE" tm:wbtype="CLAS/OC" tm:obj_info="Class" tm:position="1"/>
    </tm:all_objects>
  </tm:request>
</tm:root>`

// getTransportFrom asks GetTransport for number against a server that answers
// every request with body.
func getTransportFrom(t *testing.T, body, number string) (*TransportDetails, error) {
	t.Helper()
	rec := &adtRecorder{}
	cl := newStubbedClient(t, rec, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}, WithEnableTransports())
	return cl.GetTransport(context.Background(), number)
}

func checkTreeExample(t *testing.T, d *TransportDetails) {
	t.Helper()
	if d.Number != "TR-EXAMPLE" {
		t.Fatalf("number %q, want TR-EXAMPLE", d.Number)
	}
	if d.Type != "K" || d.Status != "D" {
		t.Errorf("type %q status %q, want K and D", d.Type, d.Status)
	}
	if d.Owner != "TESTUSER" || d.Description != "Demo request" {
		t.Errorf("owner %q desc %q", d.Owner, d.Description)
	}
	if len(d.Tasks) != 1 || d.Tasks[0].Number != "TR-EXAMPLE-T" {
		t.Fatalf("tasks %+v, want the one task TR-EXAMPLE-T", d.Tasks)
	}
	objs := d.Tasks[0].Objects
	if len(objs) != 2 || objs[0].Name != "ZCL_DEMO_ONE" || objs[1].Name != "ZDEMO_TWO" {
		t.Fatalf("task objects %+v", objs)
	}
	if objs[0].Type != "CLAS" || objs[0].WBType != "CLAS/OC" || objs[0].Position != 1 {
		t.Errorf("first object %+v", objs[0])
	}
}

// (a) A tree answer with two requests gives the asked one.
func TestGetTransport_TreeAnswerGivesAskedRequest(t *testing.T) {
	d, err := getTransportFrom(t, organizerTree, "TR-EXAMPLE")
	if err != nil {
		t.Fatalf("GetTransport: %v", err)
	}
	checkTreeExample(t, d)
}

// (b) The number is compared without regard to case.
func TestGetTransport_TreeAnswerLowerCaseNumber(t *testing.T) {
	d, err := getTransportFrom(t, organizerTree, "tr-example")
	if err != nil {
		t.Fatalf("GetTransport: %v", err)
	}
	checkTreeExample(t, d)
}

// (c) A task number gives the request the task belongs to.
func TestGetTransport_TreeAnswerTaskGivesItsRequest(t *testing.T) {
	d, err := getTransportFrom(t, organizerTree, "TR-EXAMPLE-T")
	if err != nil {
		t.Fatalf("GetTransport: %v", err)
	}
	checkTreeExample(t, d)
}

// (d) A number the tree does not hold is an error that names it, not a 404.
func TestGetTransport_TreeAnswerAbsentNumber(t *testing.T) {
	d, err := getTransportFrom(t, organizerTree, "TR-MISSING")
	if err == nil {
		t.Fatalf("want an error, got %+v", d)
	}
	if !strings.Contains(err.Error(), "TR-MISSING") {
		t.Errorf("error %q does not name the number", err)
	}
	if IsNotFoundError(err) {
		t.Errorf("error %q reads as a 404", err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		t.Errorf("error %q is an APIError", err)
	}
}

// (e) A tree with a single, different request is still an error.
func TestGetTransport_TreeAnswerSingleOtherRequest(t *testing.T) {
	d, err := getTransportFrom(t, organizerTreeSingle, "TR-EXAMPLE")
	if err == nil {
		t.Fatalf("want an error, got request %q", d.Number)
	}
	if !strings.Contains(err.Error(), "TR-EXAMPLE") {
		t.Errorf("error %q does not name the number", err)
	}
	if IsNotFoundError(err) {
		t.Errorf("error %q reads as a 404", err)
	}
}

// (f) A request straight under the root parses as before.
func TestGetTransport_DirectRequest(t *testing.T) {
	d, err := getTransportFrom(t, directRequest, "TR-EXAMPLE")
	if err != nil {
		t.Fatalf("GetTransport: %v", err)
	}
	if d.Number != "TR-EXAMPLE" || d.Type != "K" || d.Status != "D" || d.StatusText != "Modifiable" {
		t.Errorf("summary %+v", d.TransportSummary)
	}
	if d.Target != "TARGET1" || d.TargetDesc != "Demo target" || d.Client != "100" {
		t.Errorf("target %q desc %q client %q", d.Target, d.TargetDesc, d.Client)
	}
	if len(d.Objects) != 1 || d.Objects[0].Name != "ZCL_DEMO_ONE" || d.Objects[0].Position != 1 {
		t.Errorf("objects %+v", d.Objects)
	}
	if len(d.Tasks) != 1 || d.Tasks[0].Number != "TR-EXAMPLE-T" || d.Tasks[0].Parent != "TR-EXAMPLE" ||
		d.Tasks[0].Type != "S" || len(d.Tasks[0].Objects) != 1 {
		t.Errorf("tasks %+v", d.Tasks)
	}
}

// (g) A tm:target level above the bucket fills the target.
func TestGetTransport_TreeAnswerTargetLevel(t *testing.T) {
	d, err := getTransportFrom(t, organizerTreeTarget, "TR-EXAMPLE")
	if err != nil {
		t.Fatalf("GetTransport: %v", err)
	}
	if d.Number != "TR-EXAMPLE" || d.Type != "K" || d.Status != "D" {
		t.Errorf("summary %+v", d.TransportSummary)
	}
	if d.Target != "TARGET1" || d.TargetDesc != "Demo target" {
		t.Errorf("target %q desc %q, want TARGET1 and Demo target", d.Target, d.TargetDesc)
	}
}
