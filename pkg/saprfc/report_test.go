package saprfc

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/oisee/open-rfc-go/rfc"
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

// Deletes are restricted to jobs named VSP_*: any other name never reaches
// DeleteJob. A VSP_ job does, as the positive control.
func TestDeleteIfEnded_DeletesOnlyVSPJobs(t *testing.T) {
	saved := deleteJobFn
	t.Cleanup(func() { deleteJobFn = saved })
	var sent []string
	deleteJobFn = func(_ context.Context, _ *rfc.Client, jobName, _ string) error {
		sent = append(sent, jobName)
		return nil
	}
	for _, name := range []string{"ZJOB", "vsp_zreport", "SAP_REORG", "", "XVSP_ZREPORT"} {
		run := JobRun{JobName: name, JobCount: "1", Status: "F"}
		DeleteIfEnded(context.Background(), nil, &run)
		if run.Deleted || run.DeleteError != "not deleted: deletes are restricted to jobs named VSP_*" {
			t.Errorf("%q: deleted %t, delete error %q", name, run.Deleted, run.DeleteError)
		}
	}
	run := JobRun{JobName: "VSP_ZREPORT", JobCount: "1", Status: "A"}
	DeleteIfEnded(context.Background(), nil, &run)
	if !run.Deleted || run.DeleteError != "" {
		t.Errorf("VSP_ZREPORT: deleted %t, delete error %q", run.Deleted, run.DeleteError)
	}
	if !reflect.DeepEqual(sent, []string{"VSP_ZREPORT"}) {
		t.Errorf("DeleteJob got %v, want only VSP_ZREPORT", sent)
	}
}

// spoolAnswer stands in for a BAPI_XBP_JOB_SPOOLLIST_READ result.
type spoolAnswer struct {
	ret  any
	rows []map[string]any
}

func (a spoolAnswer) Get(name string) any {
	if name == "RETURN" {
		return a.ret
	}
	return nil
}
func (a spoolAnswer) Table(name string) []map[string]any {
	if name == "SPOOL_LIST" {
		return a.rows
	}
	return nil
}

// A RETURN of type E or A is an error, so the caller marks the output unread
// and the job is kept. A clean answer with no rows is an empty spool.
func TestSpoolText_ReturnDecidesBetweenErrorAndEmpty(t *testing.T) {
	for _, typ := range []string{"E", "A"} {
		got, err := spoolText(spoolAnswer{
			ret:  map[string]any{"TYPE": typ, "MESSAGE": "spool list not readable"},
			rows: []map[string]any{{"LINE": "PARTIAL"}},
		})
		if err == nil || got != "" || !strings.Contains(err.Error(), "spool list not readable") {
			t.Errorf("type %s: got %q, err %v; want an error and no text", typ, got, err)
		}
	}
	got, err := spoolText(spoolAnswer{ret: map[string]any{"TYPE": "", "MESSAGE": ""}})
	if err != nil || got != "" {
		t.Errorf("empty spool: got %q, err %v; want empty text and no error", got, err)
	}
	got, err = spoolText(spoolAnswer{ret: map[string]any{"TYPE": "S"}, rows: []map[string]any{{"LINE": "LIST  "}}})
	if err != nil || got != "LIST\n" {
		t.Errorf("spool: got %q, err %v; want %q", got, err, "LIST\n")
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
