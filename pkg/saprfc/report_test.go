package saprfc

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// A job is deleted only after its requested output was read: a failed spool
// or job log read keeps it. Both refusals happen before SAP is called, so no
// client is needed.
func TestDeleteIfEnded_KeepsAJobItCannotDelete(t *testing.T) {
	cases := []struct {
		name string
		run  JobRun
		want string
	}{
		{"output unread", JobRun{Status: "F", OutputUnread: true}, "could not be read"},
		{"cancelled, output unread", JobRun{Status: "A", OutputUnread: true}, "could not be read"},
		{"spool truncated", JobRun{Status: "F", SpoolTruncated: true}, "spool was truncated"},
		{"still running", JobRun{Status: "R"}, "has not ended"},
		{"running and unread", JobRun{Status: "R", OutputUnread: true}, "has not ended"},
	}
	for _, c := range cases {
		run := c.run
		DeleteIfEnded(context.Background(), nil, &run)
		if run.Deleted || !strings.Contains(run.DeleteError, c.want) {
			t.Errorf("%s: deleted %t, delete error %q, want it kept with %q", c.name, run.Deleted, run.DeleteError, c.want)
		}
	}
}

func TestAbapStep_CarriesTheVariantAndTheSelection(t *testing.T) {
	step := abapStep("VSP_ZREPORT", "12345678", "ZREPORT", " default ", []ReportParam{
		{Name: "p_werks", Low: "1000"},
		{Name: "S_DATUM", Kind: "S", Option: "BT", Low: "20260101", High: "20260131"},
	})
	if step["ABAP_PROGRAM_NAME"] != "ZREPORT" || step["JOBCOUNT"] != "12345678" {
		t.Errorf("step = %v", step)
	}
	if step["ABAP_VARIANT_NAME"] != "DEFAULT" {
		t.Errorf("ABAP_VARIANT_NAME = %v, want DEFAULT", step["ABAP_VARIANT_NAME"])
	}
	want := []map[string]any{
		{"SELNAME": "P_WERKS", "KIND": "P", "SIGN": "I", "OPTION": "EQ", "LOW": "1000", "HIGH": ""},
		{"SELNAME": "S_DATUM", "KIND": "S", "SIGN": "I", "OPTION": "BT", "LOW": "20260101", "HIGH": "20260131"},
	}
	if got := step["SELINFO"]; !reflect.DeepEqual(got, want) {
		t.Errorf("SELINFO = %v, want %v", got, want)
	}
	if _, ok := step["ALLPRIPAR"]; !ok {
		t.Error("without print parameters the step writes no spool")
	}
}

func TestAbapStep_NoVariantNoSelection(t *testing.T) {
	step := abapStep("VSP_ZREPORT", "1", "ZREPORT", "", nil)
	if _, ok := step["ABAP_VARIANT_NAME"]; ok {
		t.Error("an empty variant must not be sent")
	}
	if _, ok := step["SELINFO"]; ok {
		t.Error("an empty selection must not be sent")
	}
}
