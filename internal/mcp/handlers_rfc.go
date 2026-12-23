// handlers_rfc.go adds classic RFC to the universal SAP tool: action="rfc" with
// an op in params. RFC is a second protocol to the same system (gateway instead
// of HTTP/ADT), served by the SDK-free open-rfc-go client. It is one action, not
// a family of tools, so the MCP tool space stays a single SAP tool.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	openrfc "github.com/oisee/open-rfc-go/rfc"

	"github.com/oisee/vibing-steampunk/pkg/adt"
	"github.com/oisee/vibing-steampunk/pkg/config"
	"github.com/oisee/vibing-steampunk/pkg/saprfc"
)

// routeRFCAction handles SAP(action="rfc", …).
//
//	SAP(action="rfc", params={"op":"info"})                       — RFC_SYSTEM_INFO
//	SAP(action="rfc", params={"op":"ping"})                       — RFC_PING
//	SAP(action="rfc", params={"op":"probe"})                      — system fingerprint:
//	    release, components, helper presence, and what this user may call
//	SAP(action="rfc", target="BAPI_USER_*", params={"op":"search"})
//	SAP(action="rfc", target="STFC_CONNECTION")                   — describe (default)
//	SAP(action="rfc", target="Z_DOUBLE", params={"op":"call","args":{"N":21}})
//	SAP(action="rfc", target="T000", params={"op":"read_table","fields":["MANDT"],"top":5})
//	SAP(action="rfc", target="ZREPORT", params={"op":"run","variant":"V1","params":{"P_WERKS":"1000"}})
//	                                                                — background job, spool, job log
//	SAP(action="rfc", target="VSP_ZREPORT", params={"op":"job","job_count":"12345678"})
//
// The destination is this server's own gateway. params host / sysnr / port may
// only name it again: one that differs is refused, because the configured RFC
// credentials only go to the server's own system. params user picks another
// RFC logon user on that gateway.
func (s *Server) routeRFCAction(ctx context.Context, action, objectType, objectName string, params map[string]any) (result *mcp.CallToolResult, handled bool, rfcErr error) {
	if action != "rfc" {
		return nil, false, nil
	}
	if isVerifyLoginCall(action, params) {
		return s.handleVerifyLogin(ctx, params), true, nil
	}
	// The target is a plain name (FM or table), so parseTarget puts it in objectType.
	name := strings.TrimSpace(objectName)
	if name == "" {
		name = strings.TrimSpace(objectType)
	}
	op := strings.ToLower(getStringParam(params, "op"))
	if op == "" {
		switch {
		case name == "":
			op = "info"
		case params["args"] != nil:
			op = "call"
		default:
			op = "describe"
		}
	}
	// With an explicit op the name may also come as a named parameter, which is
	// how the help has always spelled read_table and search.
	if name == "" {
		if key := rfcNameKey(op); key != "" {
			name = strings.TrimSpace(getStringParam(params, key))
		}
	}

	// run starts a background job that does whatever the report does, so it
	// passes the safety configuration first, as ExecuteABAP does (OpWorkflow):
	// --read-only and --disallowed-ops W refuse it before any connection.
	if op == "run" {
		if err := s.adtClient.Safety().CheckOperation(adt.OpWorkflow, "RunReport"); err != nil {
			return nil, true, err
		}
	}

	// Executing a function module does whatever the module does — post a
	// document, change a user, start a job — so "call" is gated like
	// ExecuteABAP, as a workflow operation, which --read-only refuses. It is
	// checked before logon, so a refused call sends nothing to the gateway.
	// Apart from run, gated above, the other ops only read: system info, ping,
	// the interface metadata, TFDIR/TADIR/CVERS and RFC_READ_TABLE rows, and
	// RFC_SIMULATE_AUTH_CHECK.
	if op == "call" {
		if err := s.adtClient.Safety().CheckOperation(adt.OpWorkflow, "RFCCall"); err != nil {
			return nil, true, err
		}
	}
	// "delete" removes the job from SM37 after its output was read: a delete,
	// refused under --read-only and --disallowed-ops D before any connection.
	if want, ok := getBoolParam(params, "delete"); ok && want && (op == "run" || op == "job") {
		if err := s.adtClient.Safety().CheckOperation(adt.OpDelete, "RFCDeleteJob"); err != nil {
			return nil, true, err
		}
	}
	// A caller's WHERE clause goes to RFC_READ_TABLE as written: a free
	// query on any table, so --block-free-sql refuses it as it refuses
	// RunQuery. A read without one, and search's own TFDIR filter, stay.
	switch op {
	case "source":
		// A wrong type or section is refused before the gateway is dialled.
		if err := saprfc.ValidateSource(sourceKind(params), name, sourceSub(params)); err != nil {
			return nil, true, err
		}
	case "read_table", "read-table", "table":
		if strings.TrimSpace(getStringParam(params, "where")) != "" {
			if err := s.adtClient.Safety().CheckOperation(adt.OpFreeSQL, "RFCReadTable"); err != nil {
				return nil, true, err
			}
		}
	}

	c, release, err := s.rfcClientFor(ctx, params)
	if err != nil {
		return nil, true, err
	}
	defer release()

	// A dead shared connection must not poison every later call.
	defer func() {
		if rfcErr != nil && (errors.Is(rfcErr, openrfc.ErrTransport) || errors.Is(rfcErr, openrfc.ErrClosed)) {
			s.dropSharedRFC(ctx)
		}
	}()

	switch op {
	case "info":
		r, err := c.Call(ctx, "RFC_SYSTEM_INFO", nil)
		if err != nil {
			return nil, true, err
		}
		return rfcResult(r.Get("RFCSI_EXPORT"))
	case "probe":
		dest, derr := s.rfcDestination(params)
		if derr != nil {
			return nil, true, derr
		}
		probe, perr := saprfc.RunProbe(ctx, c, dest)
		if perr != nil {
			return nil, true, perr
		}
		return rfcResult(probe)
	case "ping":
		if _, err := c.Call(ctx, "RFC_PING", nil); err != nil {
			return nil, true, err
		}
		return mcp.NewToolResultText("ok"), true, nil
	case "describe":
		if name == "" {
			return nil, true, fmt.Errorf("describe needs a function module in target")
		}
		tool, err := c.DescribeTool(ctx, strings.ToUpper(name))
		if err != nil {
			return nil, true, err
		}
		return rfcResult(tool)
	case "call":
		if name == "" {
			return nil, true, fmt.Errorf("call needs a function module in target")
		}
		args, _ := params["args"].(map[string]any)
		r, err := c.Call(ctx, strings.ToUpper(name), openrfc.Params(args))
		if err != nil {
			return nil, true, err
		}
		return rfcResult(r)
	case "search":
		like := strings.ReplaceAll(strings.ToUpper(name), "*", "%")
		if like == "" {
			return nil, true, fmt.Errorf("search needs a name mask in target")
		}
		if !strings.Contains(like, "%") {
			like = "%" + like + "%"
		}
		where := "FUNCNAME LIKE '" + like + "'"
		if all, ok := getBoolParam(params, "all"); !ok || !all {
			// 'R' and 'X' are both remote-enabled; 'X' additionally marks the
			// interface basXML-capable, which SAP sets on every FM with
			// deep/nested parameters. See pkg/saprfc/adt.go.
			where += " AND FMODE IN ( 'R', 'X' )"
		}
		rows, err := saprfc.ReadTable(ctx, c, "TFDIR", where, []string{"FUNCNAME", "PNAME"}, intParam(params, "top", 100))
		if err != nil {
			return nil, true, err
		}
		return rfcResult(rows)
	case "read_table", "read-table", "table":
		if name == "" {
			return nil, true, fmt.Errorf("read_table needs a table name in target")
		}
		fields, err := rfcFieldList(params["fields"])
		if err != nil {
			return nil, true, err
		}
		rows, err := saprfc.ReadTable(ctx, c, strings.ToUpper(name), getStringParam(params, "where"), fields, intParam(params, "top", 0))
		if err != nil {
			return nil, true, err
		}
		return rfcResult(rows)
	case "run":
		if name == "" {
			return nil, true, fmt.Errorf("run needs a report in target")
		}
		sel, err := reportParams(params["params"])
		if err != nil {
			return nil, true, err
		}
		wait := time.Duration(intParam(params, "wait", 60)) * time.Second
		if wait > maxReportWait {
			wait = maxReportWait
		}
		run, err := saprfc.RunReportWith(ctx, c, saprfc.ReportRequest{
			Report: name, JobName: getStringParam(params, "job_name"),
			Variant: getStringParam(params, "variant"), Params: sel, Wait: wait,
		})
		if err != nil {
			return nil, true, err
		}
		readJobOutput(ctx, c, run, params)
		return rfcResult(run)
	case "source":
		// Reads only, through a fixed set of reading function modules, so it
		// stays available under --read-only where "call" does not.
		src, err := saprfc.ReadSource(ctx, c, sourceKind(params), name, sourceSub(params))
		if err != nil {
			return nil, true, err
		}
		return rfcResult(src)
	case "job":
		count := strings.TrimSpace(getStringParam(params, "job_count"))
		if name == "" || count == "" {
			return nil, true, fmt.Errorf("job needs the job name in target and job_count")
		}
		status, text, err := saprfc.JobStatus(ctx, c, strings.ToUpper(name), count)
		if err != nil {
			return nil, true, err
		}
		if status == "" {
			return nil, true, fmt.Errorf("no job %s / %s", strings.ToUpper(name), count)
		}
		run := &saprfc.JobRun{JobName: strings.ToUpper(name), JobCount: count, Status: status, StatusFor: text}
		readJobOutput(ctx, c, run, params)
		return rfcResult(run)
	}
	return nil, true, fmt.Errorf("unknown rfc op %q (info, ping, probe, describe, call, search, read_table, source, run, job)", op)
}

// isVerifyLoginCall reports whether SAP(action, params) asks for a logon
// check: action "rfc", params.op exactly the string "info" and
// params.verify_login the boolean true. Anything else, "INFO", " info ", a
// string "true", takes the ordinary RFC route. routeRFCAction and
// identityRefusal both decide with this one function.
func isVerifyLoginCall(action string, params map[string]any) bool {
	if strings.ToLower(strings.TrimSpace(action)) != "rfc" {
		return false
	}
	op, _ := params["op"].(string)
	verify, _ := params["verify_login"].(bool)
	return op == "info" && verify
}

// handleVerifyLogin answers SAP(action="rfc", params={"op":"info",
// "verify_login":true}). The check goes only to this server's own system, so
// a host, sysnr, port or user param refuses it before anything is dialled.
//
// The logon is SAP_USER, SAP_CLIENT and SAP_PASSWORD from the environment as
// it was before ./.env loaded, and nothing else: not the server's own logon,
// not rfc_user/rfc_password or VSP_<NAME>_RFC_PASSWORD. SAP_CLIENT must be
// this server's client, and SAP_URL, when set, its URL; otherwise nothing is
// dialled.
func (s *Server) handleVerifyLogin(ctx context.Context, params map[string]any) *mcp.CallToolResult {
	notStarted := func(cause string) *mcp.CallToolResult {
		return verifyLoginResult(saprfc.NotStarted(saprfc.StagePrecheck, cause))
	}
	for _, key := range []string{"host", "sysnr", "port", "user"} {
		if _, ok := params[key]; ok {
			return notStarted(saprfc.CauseSettingsMismatch)
		}
	}

	env := s.config.StartupEnviron
	user, password := startupEnv(env, "SAP_USER"), startupEnv(env, "SAP_PASSWORD")
	client := strings.TrimSpace(startupEnv(env, "SAP_CLIENT"))
	if user == "" || password == "" || client == "" {
		return notStarted(saprfc.CauseMissingSettings)
	}
	if s.passwordRefused(user, password) != nil {
		return notStarted("") // an ADT 401 has no agreed cause
	}
	ownClient := strings.TrimSpace(s.config.Client)
	if ownClient == "" {
		ownClient = defaultSAPClient
	}
	if client != ownClient {
		return notStarted(saprfc.CauseSettingsMismatch)
	}
	if url := startupEnv(env, "SAP_URL"); url != "" && !sameSystem(url, client, s.config.BaseURL, ownClient) {
		return notStarted(saprfc.CauseSettingsMismatch)
	}

	// The own system's gateway address only; every other credential field
	// stays empty.
	in := saprfc.Input{
		URL:      s.config.BaseURL,
		User:     user,
		Password: password,
		Client:   client,
		Language: "E",

		TransportCmd: len(s.config.TransportCmd) > 0,
	}
	// An unreadable .vsp.json may name another gateway for this system, so the
	// password is not sent to one guessed from the URL.
	cfg, _, err := config.LoadSystems()
	if err != nil {
		return notStarted(saprfc.CauseConfigUnreadable)
	}
	if cfg != nil {
		_, sys, ok, oerr := s.ownSystem(cfg)
		if oerr != nil {
			return notStarted(saprfc.CauseSettingsMismatch)
		}
		if ok {
			in.RFCHost, in.RFCSysnr, in.RFCPort = sys.RFCHost, sys.RFCSysnr, sys.RFCPort
		}
	}
	if s.adtClient != nil {
		if pin, _, _ := s.adtClient.IdentityStatus(); pin != nil {
			in.Expect = pin
		}
	}
	p, err := saprfc.Resolve(in)
	if err != nil {
		return notStarted(saprfc.CauseMissingSettings)
	}
	r := verifyLogin(ctx, p)
	if line := r.LogLine(); line != "" {
		fmt.Fprintf(os.Stderr, "[RFC] logon check: %s\n", line)
	}
	return verifyLoginResult(r)
}

// verifyLogin is saprfc.VerifyLogin, a variable so a test can see the
// parameters a logon check would dial with.
var verifyLogin = saprfc.VerifyLogin

// startupEnv is the value of key in env (os.Environ form), "" when absent.
// Names match case-insensitively on Windows, as os.Getenv does there.
func startupEnv(env []string, key string) string {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && (k == key || runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			return v
		}
	}
	return ""
}

// verifyLoginResult is the logon check's answer: one text block of compact
// JSON, an error result unless the logon was verified. The text alone gives the
// outcome; structuredContent only says why it is unknown or not_started.
func verifyLoginResult(r saprfc.VerifyResult) *mcp.CallToolResult {
	data, err := json.Marshal(r)
	if err != nil {
		return newToolResultError(`{"reason":"unknown"}`)
	}
	result := mcp.NewToolResultText(string(data))
	result.IsError = !r.Verified
	if r.Diagnosis.Cause != "" {
		result.StructuredContent = r.Diagnosis
	}
	return result
}

// rfcClientFor returns a client for this call and a release function. Calls
// without a destination override share one connection pool for the life of the
// server — an RFC logon per tool call is slow and needless — while a call that
// overrides host/sysnr/port/user gets its own client, closed on release.
//
// Nothing is handed out once ADT refused the same password: the pool logs on
// again by itself when a session has died.
func (s *Server) rfcClientFor(ctx context.Context, params map[string]any) (*openrfc.Client, func(), error) {
	if err := s.rfcLogonRefused(params); err != nil {
		return nil, nil, err
	}
	overridden := getStringParam(params, "host") != "" || getStringParam(params, "sysnr") != "" ||
		getStringParam(params, "user") != "" || intParam(params, "port", 0) != 0
	if overridden {
		c, err := s.dialRFC(ctx, params)
		if err != nil {
			return nil, nil, err
		}
		return c, func() { _ = c.Close(ctx) }, nil
	}

	s.rfcMu.Lock()
	defer s.rfcMu.Unlock()
	if s.rfcShared == nil {
		c, err := s.dialRFC(ctx, params)
		if err != nil {
			return nil, nil, err
		}
		s.rfcShared = c
		s.startRFCKeepAlive()
	}
	s.rfcLastUsed = time.Now()
	return s.rfcShared, func() {}, nil
}

// rfcKeepAliveInterval is how often an idle shared connection is pinged. SAP
// gateways and work processes drop conversations that go quiet, and an MCP
// session can sit idle for a long time between a user's questions. One minute is
// deliberately conservative: an RFC_PING is a few hundred bytes, far cheaper than
// the logon a dropped connection would cost.
const rfcKeepAliveInterval = time.Minute

// startRFCKeepAlive pings the shared connection while it is idle, so the next
// tool call does not pay for a fresh logon (or fail outright). It exits once the
// shared client is gone. Must be called with rfcMu held.
func (s *Server) startRFCKeepAlive() {
	go func() {
		ticker := time.NewTicker(rfcKeepAliveInterval)
		defer ticker.Stop()
		for range ticker.C {
			s.rfcMu.Lock()
			c := s.rfcShared
			idle := time.Since(s.rfcLastUsed)
			s.rfcMu.Unlock()
			if c == nil {
				return // the client was dropped; nothing to keep alive
			}
			if s.rfcLogonRefused(nil) != nil {
				s.dropSharedRFC(context.Background()) // a ping may log on again
				return
			}
			if idle < rfcKeepAliveInterval {
				continue // a real call kept it warm
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, err := c.Call(ctx, "RFC_PING", nil)
			cancel()
			if err != nil {
				// The connection is gone: forget it so the next call redials.
				s.dropSharedRFC(context.Background())
				return
			}
		}
	}()
}

// dropSharedRFC forgets a shared client whose connection died, so the next call
// logs on again instead of failing forever.
func (s *Server) dropSharedRFC(ctx context.Context) {
	s.rfcMu.Lock()
	defer s.rfcMu.Unlock()
	if s.rfcShared != nil {
		_ = s.rfcShared.Close(ctx)
		s.rfcShared = nil
	}
}

// dialRFC resolves the destination for this server's system, honouring per-call
// overrides and the RFC settings of this server's .vsp.json system.
func (s *Server) dialRFC(ctx context.Context, params map[string]any) (*openrfc.Client, error) {
	if err := s.rfcLogonRefused(params); err != nil {
		return nil, err
	}
	dest, err := s.rfcDestination(params)
	if err != nil {
		return nil, err
	}
	c, err := saprfc.Open(ctx, dest)
	if err != nil {
		return nil, fmt.Errorf("RFC logon to %s:%d failed: %w", dest.Host, dest.Port, err)
	}
	return c, nil
}

// passwordRefused is ADT's refusal when user and password are the ones it was
// about, else nil. Over RFC they would count as one more failed logon.
func (s *Server) passwordRefused(user, password string) error {
	err := s.adtClient.LogonRefused()
	if err != nil && strings.EqualFold(user, s.config.Username) && password == s.config.Password {
		return err
	}
	return nil
}

// rfcLogonRefused is passwordRefused for the logon an RFC call with params
// would use.
func (s *Server) rfcLogonRefused(params map[string]any) error {
	if s.adtClient.LogonRefused() == nil {
		return nil
	}
	dest, err := s.rfcDestination(params)
	if err != nil {
		return err
	}
	return s.passwordRefused(dest.User, dest.Password.Reveal())
}

// rfcDestination resolves where an RFC call goes: this server's system, the RFC
// settings of its .vsp.json entry, and any per-call override.
func (s *Server) rfcDestination(params map[string]any) (saprfc.Params, error) {
	// The RFC logon defaults to this server's own logon. SAP_USER/SAP_PASSWORD
	// are consulted only for a server without one (cookie or SSO logon), and
	// only when SAP_URL and SAP_CLIENT name this very system: a .env in the
	// working directory usually holds one system's, and every server loads
	// it, so a server connected to another system would otherwise log on over
	// RFC as that system's user.
	in := saprfc.Input{
		URL:      s.config.BaseURL,
		User:     s.config.Username,
		Password: s.config.Password,
		Client:   s.config.Client,
		Language: s.config.Language,

		TransportCmd: len(s.config.TransportCmd) > 0,
	}
	if in.User == "" && sameSystem(os.Getenv("SAP_URL"), os.Getenv("SAP_CLIENT"), s.config.BaseURL, s.config.Client) {
		in.User, in.Password = os.Getenv("SAP_USER"), os.Getenv("SAP_PASSWORD")
	}
	// Per-system RFC settings of this server's own .vsp.json system. Taking the
	// default system's instead sent every other server to the default system's
	// gateway, with the default system's RFC credentials.
	if cfg, _, err := config.LoadSystems(); err == nil && cfg != nil {
		name, sys, ok, oerr := s.ownSystem(cfg)
		if oerr != nil {
			return saprfc.Params{}, oerr
		}
		if ok {
			in.RFCHost, in.RFCSysnr, in.RFCPort = sys.RFCHost, sys.RFCSysnr, sys.RFCPort
			// The entry as written, not GetSystem's view of it, which fills an
			// empty rfc_user/rfc_password from SAP_USER/SAP_PASSWORD.
			in.RFCUser, in.RFCPassword = sys.RFCUser, sys.RFCPassword
			if in.RFCPassword == "" {
				in.RFCPassword = os.Getenv(fmt.Sprintf("VSP_%s_RFC_PASSWORD", strings.ToUpper(name)))
			}
		}
	}
	in.HostFlag = getStringParam(params, "host")
	in.SysnrFlag = getStringParam(params, "sysnr")
	in.UserFlag = getStringParam(params, "user")
	in.PortFlag = intParam(params, "port", 0)
	// The server's identity pin goes with the RFC logon: a per-call user that
	// contradicts it is refused before dialling, and the system behind the
	// gateway is checked after logon (saprfc.OpenWithTimeout).
	if s.adtClient != nil {
		if pin, _, _ := s.adtClient.IdentityStatus(); pin != nil {
			in.Expect = pin
		}
	}

	// The credentials above belong to this server's own gateway. A per-call
	// host or sysnr that points anywhere else would carry them there, to a
	// destination the caller chose, so such a call is refused before any
	// connection rather than sent the configured password.
	if err := checkRFCOverride(in); err != nil {
		return saprfc.Params{}, err
	}

	return saprfc.Resolve(in)
}

// checkRFCOverride refuses a per-call host, sysnr or port that makes the
// destination differ from the one resolved from this server's own settings.
// Each of them can point the configured credentials somewhere else: another
// host, another instance on the same host, or another service on a port of
// the caller's choosing. Naming the server's own destination explicitly is
// allowed.
func checkRFCOverride(in saprfc.Input) error {
	if in.HostFlag == "" && in.SysnrFlag == "" && in.PortFlag == 0 {
		return nil
	}
	host, sysnr := in.RFCHost, in.RFCSysnr
	if host == "" || sysnr == "" {
		uHost, uSysnr := saprfc.SysnrFromURL(in.URL)
		if host == "" {
			host = uHost
		}
		if sysnr == "" {
			sysnr = uSysnr
		}
	}
	// The destination as saprfc.Resolve builds it: port from the flag, else
	// rfc_port, else the instance's gateway 3300 + sysnr.
	dest := func(h, nr string, flagPort int) (string, string, int) {
		nr = strings.TrimSpace(nr)
		if nr == "" {
			nr = "00"
		}
		if n, err := strconv.Atoi(nr); err == nil {
			nr = fmt.Sprintf("%02d", n)
		}
		port := flagPort
		if port == 0 {
			port = in.RFCPort
		}
		if port == 0 {
			if n, err := strconv.Atoi(nr); err == nil {
				port = 3300 + n
			}
		}
		return strings.ToLower(strings.TrimSpace(h)), nr, port
	}
	ownHost, ownSysnr, ownPort := dest(host, sysnr, 0)
	wantHost, wantSysnr, wantPort := dest(firstNonEmptyStr(in.HostFlag, host), firstNonEmptyStr(in.SysnrFlag, sysnr), in.PortFlag)
	if wantHost == ownHost && wantSysnr == ownSysnr && wantPort == ownPort {
		return nil
	}
	return fmt.Errorf("rfc destination override %s/%s port %d is blocked: it differs from this server's own gateway %s/%s port %d, "+
		"and the configured RFC credentials are not sent to another destination "+
		"(configure that system in .vsp.json and use a server connected to it)",
		wantHost, wantSysnr, wantPort, ownHost, ownSysnr, ownPort)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ownSystem is this server's entry in .vsp.json, as written: the one named by
// -s / SAP_SYSTEM, otherwise the one entry whose URL and client are this
// server's. None when there is more than one -- borrowing another system's
// settings is worse than having none. With no match, a default entry without
// a URL still applies, as every default did before: an entry that only names
// a gateway has nothing to match on.
//
// A named entry is used only when it has no URL, or its URL and client are
// this server's. A name that points at another system than SAP_URL/SAP_CLIENT
// is an error, not a choice between the two: its gateway and RFC credentials
// would otherwise be used for, or carry this server's logon to, the wrong one.
func (s *Server) ownSystem(cfg *config.SystemsConfig) (string, config.SystemConfig, bool, error) {
	if s.config.SystemName != "" {
		sys, ok := cfg.Systems[s.config.SystemName]
		if !ok {
			return "", config.SystemConfig{}, false, nil
		}
		if err := NamedSystemMismatch(s.config.SystemName, sys, s.config.BaseURL, s.config.Client); err != nil {
			return "", config.SystemConfig{}, false, err
		}
		return s.config.SystemName, sys, true, nil
	}
	found, matches := "", 0
	for name, sys := range cfg.Systems {
		if sys.URL == "" || !sameSystem(sys.URL, sys.Client, s.config.BaseURL, s.config.Client) {
			continue
		}
		found, matches = name, matches+1
	}
	switch {
	case matches == 1:
		return found, cfg.Systems[found], true, nil
	case matches == 0 && cfg.Default != "":
		if sys, ok := cfg.Systems[cfg.Default]; ok && sys.URL == "" {
			return cfg.Default, sys, true, nil
		}
	}
	return "", config.SystemConfig{}, false, nil
}

// NamedSystemMismatch reports a .vsp.json entry, named by -s / SAP_SYSTEM,
// whose URL or client is not the system the server is connected to. An entry
// without a URL (one that only names a gateway) matches any server.
func NamedSystemMismatch(name string, sys config.SystemConfig, baseURL, client string) error {
	if sys.URL == "" || sameSystem(sys.URL, sys.Client, baseURL, client) {
		return nil
	}
	orDefault := func(c string) string {
		if c = strings.TrimSpace(c); c == "" {
			return defaultSAPClient
		}
		return c
	}
	return fmt.Errorf("system %q in .vsp.json is %s client %s, but this server is connected to %s client %s: "+
		"its RFC settings are not used for another system (make -s/SAP_SYSTEM and SAP_URL/SAP_CLIENT name the same system)",
		name, sys.URL, orDefault(sys.Client), baseURL, orDefault(client))
}

// defaultSAPClient is the client a logon without one goes to.
const defaultSAPClient = "001"

// sameSystem says whether two URL/client pairs name one system. An omitted
// client is the default client, not any client: an entry without one must
// not lend its gateway or credentials to a server on another client.
func sameSystem(urlA, clientA, urlB, clientB string) bool {
	norm := func(u string) string { return strings.ToLower(strings.TrimRight(strings.TrimSpace(u), "/")) }
	client := func(c string) string {
		if c = strings.TrimSpace(c); c == "" {
			return defaultSAPClient
		}
		return c
	}
	return urlA != "" && norm(urlA) == norm(urlB) && client(clientA) == client(clientB)
}

func rfcResult(v any) (*mcp.CallToolResult, bool, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, true, err
	}
	return mcp.NewToolResultText(string(b)), true, nil
}

func intParam(params map[string]any, key string, def int) int {
	if v, ok := getFloatParam(params, key); ok {
		return int(v)
	}
	return def
}

// rfcFieldList reads the read_table "fields" parameter: a JSON list or a
// comma-separated string. Names are trimmed and upper-cased; empty ones are
// dropped. A missing parameter means all fields.
func rfcFieldList(v any) ([]string, error) {
	var items []string
	switch raw := v.(type) {
	case nil:
		return nil, nil
	case string:
		items = strings.Split(raw, ",")
	case []any:
		for _, f := range raw {
			items = append(items, fmt.Sprint(f))
		}
	default:
		return nil, fmt.Errorf(`fields must be a list ["A","B"] or a string "A,B", got %T`, v)
	}
	var fields []string
	for _, f := range items {
		if f = strings.ToUpper(strings.TrimSpace(f)); f != "" {
			fields = append(fields, f)
		}
	}
	return fields, nil
}

// maxReportWait caps how long a run waits for its job. A report that runs
// longer is left running; op "job" picks up its outcome later.
const maxReportWait = 5 * time.Minute

// The RFC calls behind readJobOutput, replaced in tests.
var (
	rfcReadSpool     = saprfc.ReadSpool
	rfcReadJobLog    = saprfc.ReadJobLog
	rfcDeleteIfEnded = saprfc.DeleteIfEnded
)

// readJobOutput adds what a job left behind to run: once it has ended
// (finished or cancelled), its log and its spool list. Neither is worth failing the call over -- the job
// ran either way -- so a read that fails is reported in the result instead.
func readJobOutput(ctx context.Context, c *openrfc.Client, run *saprfc.JobRun, params map[string]any) {
	ended := run.Status == "F" || run.Status == "A"
	if want, ok := getBoolParam(params, "spool"); (!ok || want) && ended {
		if spool, err := rfcReadSpool(ctx, c, run.JobName, run.JobCount); err != nil {
			run.Spool = "spool unavailable: " + err.Error()
			run.OutputUnread = true
		} else {
			run.Spool, run.SpoolTruncated = truncateAtLine(spool, intParam(params, "spool_max_bytes", defaultSpoolMaxBytes))
		}
	}
	if want, ok := getBoolParam(params, "joblog"); (!ok || want) && ended {
		if log, err := rfcReadJobLog(ctx, c, run.JobName, run.JobCount); err == nil {
			run.JobLog = log
		} else {
			run.JobLog = []saprfc.JobLogEntry{{Type: "E", Text: "job log unavailable: " + err.Error()}}
			run.OutputUnread = true
		}
	}
	if want, ok := getBoolParam(params, "delete"); ok && want {
		rfcDeleteIfEnded(ctx, c, run)
	}
}

// reportParams reads a report's selection values. Either an object -- a scalar
// value is a parameter, a list of scalars a select-option of single values --
// or a list of rows as RSPARAMS spells them (name, kind, sign, option, low,
// high).
func reportParams(v any) ([]saprfc.ReportParam, error) {
	var out []saprfc.ReportParam
	switch sel := v.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		names := make([]string, 0, len(sel))
		for k := range sel {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			switch val := sel[name].(type) {
			case []any:
				for _, one := range val {
					out = append(out, saprfc.ReportParam{Name: name, Kind: "S", Low: scalar(one)})
				}
			case map[string]any:
				return nil, fmt.Errorf("selection %s: use the list form for ranges, e.g. [{\"name\": %q, \"kind\": \"S\", \"option\": \"BT\", \"low\": …, \"high\": …}]", name, name)
			default:
				out = append(out, saprfc.ReportParam{Name: name, Kind: "P", Low: scalar(val)})
			}
		}
	case []any:
		for i, raw := range sel {
			row, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("selection row %d is not an object", i+1)
			}
			get := func(k string) string {
				for key, val := range row {
					if strings.EqualFold(key, k) {
						return scalar(val)
					}
				}
				return ""
			}
			p := saprfc.ReportParam{Name: get("name"), Kind: get("kind"), Sign: get("sign"),
				Option: get("option"), Low: get("low"), High: get("high")}
			if p.Name == "" {
				p.Name = get("selname")
			}
			if p.Name == "" {
				return nil, fmt.Errorf("selection row %d has no name", i+1)
			}
			if p.Kind == "" && (p.High != "" || p.Option != "" || p.Sign != "") {
				p.Kind = "S"
			}
			out = append(out, p)
		}
	default:
		return nil, fmt.Errorf("params: an object of selection values or a list of RSPARAMS rows")
	}
	return out, nil
}

// scalar renders a JSON value as the text a selection screen takes. JSON
// numbers arrive as float64; an integer is written without a fraction.
func scalar(v any) string {
	switch n := v.(type) {
	case nil:
		return ""
	case float64:
		if n == float64(int64(n)) {
			return strconv.FormatInt(int64(n), 10)
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	case bool:
		if n {
			return "X"
		}
		return ""
	}
	return fmt.Sprint(v)
}

// rfcNameKey is the named parameter that may carry an op's object name when
// the target leaves it out. Only the one the op takes: a job_name given to
// "run" is not the report to run.
// sourceKind is the object type of an op=source call; PROG when omitted.
func sourceKind(params map[string]any) string {
	if kind := getStringParam(params, "type"); kind != "" {
		return kind
	}
	return "PROG"
}

// sourceSub is the method (METH) or section (CLAS) of an op=source call.
func sourceSub(params map[string]any) string {
	return firstNonEmptyStr(getStringParam(params, "method"), getStringParam(params, "section"))
}

func rfcNameKey(op string) string {
	switch op {
	case "run":
		return "report"
	case "job":
		return "job_name"
	case "read_table", "read-table", "table":
		return "table"
	case "search":
		return "pattern"
	case "describe", "call":
		return "function"
	case "source":
		return "name"
	}
	return ""
}

// defaultSpoolMaxBytes caps the spool list a run returns: a report without
// limits can print far more than one MCP message should carry.
const defaultSpoolMaxBytes = 256 * 1024

// truncateAtLine cuts s to at most max bytes at a line end, and says whether
// it cut. A max of zero or less keeps everything.
func truncateAtLine(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	cut := s[:max]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	return cut, true
}
