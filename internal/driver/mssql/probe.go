package mssql

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/suberahq/rida/internal/driver"
)

// TDS's PRELOGIN packet and its options, of those Rida sends.
const (
	packetPrelogin = 0x12
	optVersion     = 0x00
	optEncryption  = 0x01
	optTerminator  = 0xff

	encryptOff    = 0x00
	encryptOn     = 0x01
	encryptNotSup = 0x02
	encryptReq    = 0x03
)

// StartTLS asks for TLS as a SQL Server client does before it logs in: it
// sends a PRELOGIN packet asking for encryption, reads what the server
// will do, and completes the handshake, which TDS carries inside PRELOGIN
// packets.
func (msDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	// Two options, VERSION (6 bytes) and ENCRYPTION (1 byte), then the
	// terminator, then their data.
	const head = 5*2 + 1
	payload := make([]byte, head+6+1)
	payload[0] = optVersion
	binary.BigEndian.PutUint16(payload[1:3], head)
	binary.BigEndian.PutUint16(payload[3:5], 6)
	payload[5] = optEncryption
	binary.BigEndian.PutUint16(payload[6:8], head+6)
	binary.BigEndian.PutUint16(payload[8:10], 1)
	payload[10] = optTerminator
	payload[head+6] = encryptOn
	w := &tdsWrap{Conn: c}
	if _, err := w.Write(payload); err != nil {
		return tls.ConnectionState{}, err
	}
	reply, err := w.packet()
	if err != nil {
		return tls.ConnectionState{}, fmt.Errorf("the server did not answer as SQL Server does: %w", err)
	}
	enc, err := preloginEncryption(reply)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	if enc == encryptNotSup || enc == encryptOff && cfg.TLS == driver.TLSOff {
		return tls.ConnectionState{}, driver.ErrTLSNotOffered
	}
	conf, err := cfg.TLSConfig()
	if err != nil {
		return tls.ConnectionState{}, err
	}
	tc := tls.Client(w, conf)
	if err := tc.HandshakeContext(ctx); err != nil {
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

// preloginEncryption reads the ENCRYPTION option of the server's PRELOGIN
// reply.
func preloginEncryption(p []byte) (byte, error) {
	for i := 0; i+5 <= len(p) && p[i] != optTerminator; i += 5 {
		if p[i] != optEncryption {
			continue
		}
		off, n := int(binary.BigEndian.Uint16(p[i+1:i+3])), int(binary.BigEndian.Uint16(p[i+3:i+5]))
		if n < 1 || off >= len(p) {
			break
		}
		return p[off], nil
	}
	return 0, errors.New("the server's PRELOGIN reply says nothing of encryption; is it SQL Server?")
}

// tdsWrap carries bytes inside TDS PRELOGIN packets, as the TLS handshake
// travels before login.
type tdsWrap struct {
	net.Conn
	buf []byte
	id  byte
}

// packet reads one whole TDS packet's payload.
func (w *tdsWrap) packet() ([]byte, error) {
	head := make([]byte, 8)
	if _, err := io.ReadFull(w.Conn, head); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(head[2:4])) - 8
	if n < 0 {
		return nil, errors.New("a TDS packet too short")
	}
	body := make([]byte, n)
	_, err := io.ReadFull(w.Conn, body)
	return body, err
}

func (w *tdsWrap) Read(p []byte) (int, error) {
	for len(w.buf) == 0 {
		b, err := w.packet()
		if err != nil {
			return 0, err
		}
		w.buf = b
	}
	n := copy(p, w.buf)
	w.buf = w.buf[n:]
	return n, nil
}

func (w *tdsWrap) Write(p []byte) (int, error) {
	w.id++
	pkt := make([]byte, 8, 8+len(p))
	pkt[0], pkt[1] = packetPrelogin, 0x01 // the last packet of the message
	binary.BigEndian.PutUint16(pkt[2:4], uint16(8+len(p)))
	pkt[6] = w.id
	if _, err := w.Conn.Write(append(pkt, p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// ExplainLogin says why logging in failed, from the server's error.
func (msDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	if strings.Contains(err.Error(), "does not support encryption") {
		a := driver.Advice{Title: "The server does not offer TLS",
			Detail: "This connection requires TLS, and the server cannot encrypt connections."}
		a.Fix = driver.FixTLSPrefer
		return a, true
	}
	if cfg.TLS == driver.TLSOff && strings.Contains(err.Error(), "encryption") {
		return driver.Advice{Title: "The server only takes encrypted connections",
			Detail: "Its Force Encryption setting is on, as Azure SQL's always is.", Fix: driver.FixTLSRequire}, true
	}
	if strings.Contains(err.Error(), "certificate") && cfg.TLS == driver.TLSVerify {
		return driver.Advice{Title: "The server's certificate is not trusted",
			Detail: "SQL Server makes itself a certificate no one signed unless one is installed. Choose the CA that signs the server's, or use TLS without checking it.",
			Fix:    driver.FixChooseCA}, true
	}
	switch number(err) {
	case 18456:
		return driver.Advice{
			Title:  fmt.Sprintf("Wrong password for %s", cfg.User),
			Detail: "The server did not accept the password for this login, or the login does not exist. The server's error log says which; a server that takes Windows logins only refuses every password too.",
		}, true
	case 4060, 4063:
		return driver.Advice{
			Title:  fmt.Sprintf("%s cannot open the database %s", cfg.User, cfg.Database),
			Detail: "The login worked, but there is no database by this name, or the login has no user in it. Leave the database empty to open the login's default one.",
		}, true
	case 18470:
		return driver.Advice{Title: fmt.Sprintf("The login %s is disabled", cfg.User),
			Detail: "An administrator turned it off with ALTER LOGIN … DISABLE."}, true
	case 18487, 18488:
		return driver.Advice{Title: fmt.Sprintf("The password of %s has expired", cfg.User),
			Detail: "SQL Server wants it changed before the login is used. Change it with SQL Server's own tools, then connect again."}, true
	case 40615, 40532:
		return driver.Advice{Title: "Azure does not let this address in",
			Detail: "The server's firewall has no rule for this computer's address. Add one in the Azure portal, under the server's Networking."}, true
	case 17809, 17810:
		return driver.Advice{Title: "The server has no free connections",
			Detail: "It already has as many connections as its settings allow. Close some, or try again later."}, true
	}
	return driver.Advice{}, false
}

var _ driver.Prober = msDriver{}
