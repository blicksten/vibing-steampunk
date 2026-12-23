package saprfc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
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
			if err != nil || !readRecord(conn) {
				return
			}
			writeRecord(conn, record)
		}
		if readRecord(conn) {
			answer(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// readRecord skips one record: a four-byte length and that many bytes.
func readRecord(conn net.Conn) bool {
	var n uint32
	if err := binary.Read(conn, binary.BigEndian, &n); err != nil {
		return false
	}
	_, err := io.CopyN(io.Discard, conn, int64(n))
	return err == nil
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
	refused[1] = 0xcb                             // the function of a logon reply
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
			if want := (VerifyResult{Reason: reasonUnknown, Detail: "stage=logon cause=" + tc.cause}); got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if got := VerifyLogin(ctx, p); got != (VerifyResult{Reason: reasonCredentials}) {
		t.Errorf("got %+v, want reason %q only", got, reasonCredentials)
	}
}
