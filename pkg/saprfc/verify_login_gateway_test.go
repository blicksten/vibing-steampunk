package saprfc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// Synthetic answers of a gateway to the three handshake requests that come
// before the logon: normal client, initialize, allocate.
var handshakeReplies = []string{
	"02037f00000100000000737276000000000000003431303300000000000f20202020202020202020202020202020202020202020202006510000000000000000",
	"06010200ffff00000000000000000000000000000000000000000000000000000000000000000000434f4e56303030310000000000000000000000000000000000000000000000000000000000000007",
	"06050200ffff00000000000000000000000000000000000000000000000000000000000000000000434f4e56303030310000000000000000000000000000000000000000000000000000000000000000",
}

// fakeLogonGateway completes the handshake, reads the logon request and hands
// the connection to answer, which then closes it.
func fakeLogonGateway(t *testing.T, answer func(conn net.Conn)) (port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for _, reply := range handshakeReplies {
			record, err := hex.DecodeString(reply)
			if err != nil || readRecord(conn) == nil {
				return
			}
			writeRecord(conn, record)
		}
		// The client sends one handshake record more than it gets replies.
		for {
			request := readRecord(conn)
			if len(request) < 2 {
				return
			}
			if request[1] == logonFunction {
				answer(conn)
				return
			}
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// logonFunction is the APPC function of a record that carries a logon or its
// reply.
const logonFunction = 0xcb

// readRecord reads one record, a four-byte length and that many bytes; nil when
// the connection ends first.
func readRecord(conn net.Conn) []byte {
	var n uint32
	if err := binary.Read(conn, binary.BigEndian, &n); err != nil {
		return nil
	}
	record := make([]byte, n)
	if _, err := io.ReadFull(conn, record); err != nil {
		return nil
	}
	return record
}

func writeRecord(conn net.Conn, record []byte) {
	_, _ = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(record))), record...))
}

// open-rfc-go reports a logon that got no reply as text only. These run its
// real client, so a changed text shows up here and not as cause=other in a log.
func TestVerifyLoginCauseWithoutReply(t *testing.T) {
	refused, err := hex.DecodeString(handshakeReplies[2])
	if err != nil {
		t.Fatal(err)
	}
	refused[1] = logonFunction                    // the function of a logon reply
	binary.BigEndian.PutUint32(refused[32:], 20)  // APPC return code
	binary.BigEndian.PutUint32(refused[36:], 223) // SAP return code
	ended := append([]byte(nil), refused...)
	binary.BigEndian.PutUint32(ended[32:], 18) // the conversation ended normally
	binary.BigEndian.PutUint32(ended[36:], 0)
	untilClosed := func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) }

	for _, tc := range []struct {
		name    string
		answer  func(conn net.Conn)
		timeout time.Duration
		cause   string
	}{
		{"closed", func(conn net.Conn) { _ = conn.(*net.TCPConn).CloseWrite(); untilClosed(conn) }, 20 * time.Second, "connection_closed"},
		{"reset", func(conn net.Conn) { _ = conn.(*net.TCPConn).SetLinger(0) }, 20 * time.Second, "network_error"},
		{"return codes", func(conn net.Conn) { writeRecord(conn, refused); untilClosed(conn) }, 20 * time.Second,
			"gateway_error: APPC return code 20, SAP return code 223"},
		{"ended without data", func(conn net.Conn) { writeRecord(conn, ended); untilClosed(conn) }, 20 * time.Second, "no_data"},
		{"short record", func(conn net.Conn) { writeRecord(conn, []byte{6, 0}); untilClosed(conn) }, 20 * time.Second, "protocol_error"},
		{"silence", untilClosed, 2 * time.Second, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := verifyParams()
			p.Host, p.Port = "127.0.0.1", fakeLogonGateway(t, tc.answer)
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			got := VerifyLogin(ctx, p)
			checkUnknown(t, got, "stage=logon cause="+tc.cause)
		})
	}
}

// passwordRefusalReply is a synthetic reply in the shape of a live refusal: code
// page 1100, the text of 00 152 without a message number, and 0x0450 (3 bytes)
// after the code page. All other values are zero.
const passwordRefusalReply = "06cb00000000000000000000000000000000000000000000000000000000000c0000000000000000434f4e56303030310000850000000000000001430000000000000000000000000000000000000007" +
	"01010008010101010101000001010103000400000e0b01030106000b0000000000000000000000010601610001000161001600043131303000160450" +
	"000300000004500007000f00000000000000000000000000000000070020002e00000000000000000000000000000000000000000000000000000000" +
	"00000000000000000000000000000000000000200021000a0000000000000000000000210018000e000000000000000000000000000000180008000d" +
	"000000000000000000000000000008001100010000110013000400000000001300120004000000000012000600130000000000000000000000000000" +
	"0000000000000601300008000000000000000001300500000005000402002c4e616d65206f722070617373776f726420697320696e636f7272656374" +
	"2028726570656174206c6f676f6e290402ffff0000ffff"

// The whole way from a gateway's reply to the reason, through open-rfc-go.
func TestVerifyLoginPasswordRefusalFromGateway(t *testing.T) {
	record, err := hex.DecodeString(passwordRefusalReply)
	if err != nil {
		t.Fatal(err)
	}
	p := verifyParams()
	p.Host, p.Port = "127.0.0.1", fakeLogonGateway(t, func(conn net.Conn) {
		writeRecord(conn, record)
		_, _ = io.Copy(io.Discard, conn)
	})
	var guarded error
	p.LogonGuard = func(logon func() error) error { guarded = logon(); return guarded }
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if got := VerifyLogin(ctx, p); got != (VerifyResult{Reason: reasonCredentials}) {
		t.Errorf("got %+v, want reason %q only", got, reasonCredentials)
	}
	if !IsPasswordRefused(guarded) {
		t.Errorf("the guard saw %v, want the refused password", guarded)
	}
}

// A password open-rfc-go cannot send gives not_started without a connection.
// The library itself is asked too: it must still refuse the same passwords
// before the logon is sent, and send the longest one allowed.
func TestVerifyLoginUnsendablePasswordIsNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name, password string
		sendable       bool
	}{
		{"40 characters", strings.Repeat("x", 40), true},
		{"first and last printable", " ~", true},
		{"41 characters", strings.Repeat("x", 41), false},
		{"not ASCII", "pass\u00fc", false},
		{"control character", "pass\tx", false},
		{"DEL", "pass\x7f", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logons := make(chan struct{}, 1)
			p := verifyParams()
			p.Password = Secret(tc.password)
			p.Host, p.Port = "127.0.0.1", fakeLogonGateway(t, func(net.Conn) { logons <- struct{}{} })
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := openRFC(ctx, p, 0); err == nil {
				t.Fatal("the fake gateway logged on")
			}
			if sent := len(logons) == 1; sent != tc.sendable {
				t.Errorf("open-rfc-go sent the logon: %v, want %v", sent, tc.sendable)
			}

			n := fakeVerify(t, nil, "A4H")
			got := VerifyLogin(ctx, p)
			if tc.sendable {
				if !got.Verified {
					t.Errorf("got %+v, want verified", got)
				}
				checkVerifyCounts(t, n, 1, 1)
				return
			}
			if want := NotStarted("precheck", "unsupported_password_format"); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
			checkVerifyCounts(t, n, 0, 0)
		})
	}
}
