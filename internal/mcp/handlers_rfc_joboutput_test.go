package mcp

import (
	"context"
	"errors"
	"testing"

	openrfc "github.com/oisee/open-rfc-go/rfc"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// jobOutputStub replaces the RFC calls behind readJobOutput and records what
// was read and what the delete saw.
type jobOutputStub struct {
	spoolErr, logErr   error
	spoolRead, logRead bool
	deleteCalls        int
	deleteSawUnread    bool
}

func stubJobOutput(t *testing.T, s *jobOutputStub) {
	t.Helper()
	savedSpool, savedLog, savedDelete := rfcReadSpool, rfcReadJobLog, rfcDeleteIfEnded
	t.Cleanup(func() { rfcReadSpool, rfcReadJobLog, rfcDeleteIfEnded = savedSpool, savedLog, savedDelete })
	rfcReadSpool = func(context.Context, *openrfc.Client, string, string) (string, error) {
		s.spoolRead = true
		return "LIST", s.spoolErr
	}
	rfcReadJobLog = func(context.Context, *openrfc.Client, string, string) ([]saprfc.JobLogEntry, error) {
		s.logRead = true
		return []saprfc.JobLogEntry{{Type: "S", Text: "done"}}, s.logErr
	}
	rfcDeleteIfEnded = func(_ context.Context, _ *openrfc.Client, run *saprfc.JobRun) {
		s.deleteCalls++
		s.deleteSawUnread = run.OutputUnread
	}
}

func TestReadJobOutput_DeleteSeesWhatWasRead(t *testing.T) {
	failed := errors.New("not readable")
	cases := []struct {
		name               string
		status             string
		params             map[string]any
		spoolErr, logErr   error
		wantSpool, wantLog bool
		wantDelete         int
		wantUnread         bool
	}{
		{name: "spool fails", status: "F", params: map[string]any{"delete": true},
			spoolErr: failed, wantSpool: true, wantLog: true, wantDelete: 1, wantUnread: true},
		{name: "job log fails", status: "F", params: map[string]any{"delete": true},
			logErr: failed, wantSpool: true, wantLog: true, wantDelete: 1, wantUnread: true},
		{name: "one read fails, the other succeeds", status: "A", params: map[string]any{"delete": true},
			logErr: failed, wantSpool: true, wantLog: true, wantDelete: 1, wantUnread: true},
		{name: "cancelled, spool fails, log read", status: "A", params: map[string]any{"delete": true},
			spoolErr: failed, wantSpool: true, wantLog: true, wantDelete: 1, wantUnread: true},
		{name: "cancelled, spool and log read", status: "A", params: map[string]any{"delete": true},
			wantSpool: true, wantLog: true, wantDelete: 1},
		{name: "both read", status: "F", params: map[string]any{"delete": true},
			wantSpool: true, wantLog: true, wantDelete: 1},
		{name: "reads switched off", status: "F", params: map[string]any{"delete": true, "spool": false, "joblog": false},
			spoolErr: failed, logErr: failed, wantDelete: 1},
		{name: "running job", status: "R", params: map[string]any{"delete": true},
			spoolErr: failed, logErr: failed, wantDelete: 1},
		{name: "no delete asked", status: "F", params: map[string]any{},
			spoolErr: failed, wantSpool: true, wantLog: true, wantUnread: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &jobOutputStub{spoolErr: c.spoolErr, logErr: c.logErr}
			stubJobOutput(t, s)
			run := &saprfc.JobRun{Status: c.status}
			readJobOutput(context.Background(), nil, run, c.params)
			if s.spoolRead != c.wantSpool || s.logRead != c.wantLog {
				t.Errorf("spool read %t, log read %t; want %t, %t", s.spoolRead, s.logRead, c.wantSpool, c.wantLog)
			}
			if s.deleteCalls != c.wantDelete {
				t.Errorf("delete called %d time(s), want %d", s.deleteCalls, c.wantDelete)
			}
			if run.OutputUnread != c.wantUnread || (c.wantDelete > 0 && s.deleteSawUnread != c.wantUnread) {
				t.Errorf("unread %t, delete saw %t; want %t", run.OutputUnread, s.deleteSawUnread, c.wantUnread)
			}
		})
	}
}
