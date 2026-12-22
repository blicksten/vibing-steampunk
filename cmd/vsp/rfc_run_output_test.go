package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/oisee/open-rfc-go/rfc"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// stubRunOutput replaces the spool read and the delete behind finishRun. It
// reports whether the spool was read and what the delete saw.
func stubRunOutput(t *testing.T, spoolErr error) (spoolRead *bool, deleteSaw *[]bool) {
	t.Helper()
	savedRead, savedDelete := cliReadSpool, cliDeleteIfEnded
	t.Cleanup(func() { cliReadSpool, cliDeleteIfEnded = savedRead, savedDelete })
	read, saw := false, []bool{}
	cliReadSpool = func(context.Context, *rfc.Client, string, string) (string, error) {
		read = true
		return "LIST", spoolErr
	}
	cliDeleteIfEnded = func(_ context.Context, _ *rfc.Client, run *saprfc.JobRun) {
		saw = append(saw, run.OutputUnread)
	}
	return &read, &saw
}

func TestFinishRun_SpoolFailureKeepsTheJob(t *testing.T) {
	read, saw := stubRunOutput(t, errors.New("spool gone"))
	run := &saprfc.JobRun{Status: "F"}
	finishRun(context.Background(), nil, run, true, true)
	if !*read || len(*saw) != 1 || !(*saw)[0] {
		t.Fatalf("spool read %t, delete saw unread %v: a failed spool read must reach the delete as unread", *read, *saw)
	}
}

func TestFinishRun_SpoolReadThenDelete(t *testing.T) {
	read, saw := stubRunOutput(t, nil)
	run := &saprfc.JobRun{Status: "F"}
	finishRun(context.Background(), nil, run, true, true)
	if !*read || run.Spool != "LIST" || len(*saw) != 1 || (*saw)[0] {
		t.Fatalf("spool read %t (%q), delete saw unread %v", *read, run.Spool, *saw)
	}
}

// A cancelled job (status A) is deleted too, so its spool is read first.
func TestFinishRun_CancelledSpoolFailureKeepsTheJob(t *testing.T) {
	read, saw := stubRunOutput(t, errors.New("spool gone"))
	finishRun(context.Background(), nil, &saprfc.JobRun{Status: "A"}, true, true)
	if !*read || len(*saw) != 1 || !(*saw)[0] {
		t.Fatalf("spool read %t, delete saw unread %v: a cancelled job's failed spool read must keep it", *read, *saw)
	}
}

func TestFinishRun_CancelledSpoolReadThenDelete(t *testing.T) {
	read, saw := stubRunOutput(t, nil)
	run := &saprfc.JobRun{Status: "A"}
	finishRun(context.Background(), nil, run, true, true)
	if !*read || run.Spool != "LIST" || len(*saw) != 1 || (*saw)[0] {
		t.Fatalf("spool read %t (%q), delete saw unread %v", *read, run.Spool, *saw)
	}
}

// --delete without --spool: nothing was asked for, so nothing is unread.
func TestFinishRun_DeleteWithoutSpool(t *testing.T) {
	read, saw := stubRunOutput(t, errors.New("must not be read"))
	run := &saprfc.JobRun{Status: "F"}
	finishRun(context.Background(), nil, run, false, true)
	if *read || len(*saw) != 1 || (*saw)[0] {
		t.Fatalf("spool read %t, delete saw unread %v", *read, *saw)
	}
}

func TestFinishRun_NoDeleteUnlessAsked(t *testing.T) {
	_, saw := stubRunOutput(t, errors.New("spool gone"))
	finishRun(context.Background(), nil, &saprfc.JobRun{Status: "F"}, true, false)
	if len(*saw) != 0 {
		t.Fatalf("delete called without --delete: %v", *saw)
	}
}

// Invalid source arguments are refused before the gateway is dialled.
func TestRFCCLI_SourceValidatesBeforeDialling(t *testing.T) {
	dials := rfcCLITestEnv(t, false)
	err := rfcSourceCmd.RunE(rfcSourceCmd, []string{"BOGUS", "ZDEMO"})
	if err == nil || !strings.Contains(err.Error(), "unknown source type") {
		t.Fatalf("want the validation error, got %v", err)
	}
	if n := dials(); n != 0 {
		t.Errorf("an invalid source request dialled the gateway %d time(s)", n)
	}
}
