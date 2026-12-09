package core

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// StepState is how far one step of a connection test got.
type StepState string

const (
	StepWaiting StepState = "waiting"
	StepRunning StepState = "running"
	StepDone    StepState = "done"
	// StepWarn passed, with something to know, such as no TLS.
	StepWarn       StepState = "warn"
	StepFailed     StepState = "failed"
	StepSkipped    StepState = "skipped"
	StepNotReached StepState = "notReached"
)

// TestStep is one step of a connection test.
type TestStep struct {
	Name   string    `json:"name"`
	State  StepState `json:"state"`
	Detail string    `json:"detail"`
	Ms     float64   `json:"ms"`
}

// ConnTest is a connection tested one step at a time.
type ConnTest struct {
	Steps         []TestStep `json:"steps"`
	OK            bool       `json:"ok"`
	ServerVersion string     `json:"serverVersion"`
	// Advice explains a failed step; nil when every step passed.
	Advice *driver.Advice `json:"advice"`
}

// How long each step may take.
var (
	lookupTimeout = 5 * time.Second
	dialTimeout   = 10 * time.Second
	tlsTimeout    = 10 * time.Second
	loginTimeout  = 15 * time.Second
)

// Diagnose tests a connection the way Connect would open it, one step at a
// time: look up the host name, open the port, start TLS, log in. It stops
// at the first step that fails and explains it. onStep, when set, gets the
// steps after each change, so a slow step shows as running.
func (m *Manager) Diagnose(ctx context.Context, driverName string, cfg driver.ConnConfig, onStep func([]TestStep)) (ConnTest, error) {
	drv, err := driver.Lookup(driverName)
	if err != nil {
		return ConnTest{}, err
	}
	if drv.Capabilities().File {
		return diagnoseFile(ctx, drv, cfg, onStep), nil
	}
	info := drv.Info()
	port := cfg.Port
	if port == 0 {
		port = info.DefaultPort
	}
	login := "Log in as " + cfg.User
	switch {
	case info.NoUser:
		login = "Log in with the " + cmp.Or(info.PasswordLabel, "password")
	case cfg.User == "":
		login = "Log in as the default user"
	}
	t := ConnTest{Steps: []TestStep{
		{Name: "Look up host name", State: StepWaiting},
		{Name: fmt.Sprintf("Open port %d", port), State: StepWaiting},
		{Name: "TLS handshake", State: StepWaiting},
		{Name: login, State: StepWaiting},
	}}
	// The steps in order; a tunnel opens first.
	stepTunnel, stepLookup, stepPort, stepTLS, stepLogin := -1, 0, 1, 2, 3
	tunnel := cfg.Tunnel
	if tunnel != nil {
		t.Steps = append([]TestStep{{Name: "Open SSH tunnel through " + tunnel.Name(), State: StepWaiting}}, t.Steps...)
		stepTunnel, stepLookup, stepPort, stepTLS, stepLogin = 0, 1, 2, 3, 4
	}
	report := func() {
		if onStep != nil {
			onStep(append([]TestStep(nil), t.Steps...))
		}
	}
	var started time.Time
	begin := func(i int) {
		t.Steps[i].State = StepRunning
		started = time.Now()
		report()
	}
	end := func(i int, st StepState, detail string) {
		t.Steps[i].State, t.Steps[i].Detail = st, detail
		if st != StepSkipped {
			t.Steps[i].Ms = float64(time.Since(started).Microseconds()) / 1000
		}
		report()
	}
	fail := func(i int, detail string, a driver.Advice) (ConnTest, error) {
		end(i, StepFailed, detail)
		for j := i + 1; j < len(t.Steps); j++ {
			t.Steps[j].State = StepNotReached
		}
		t.Advice = &a
		report()
		return t, nil
	}

	if tunnel != nil {
		begin(stepTunnel)
		sctx, cancel := context.WithTimeout(ctx, loginTimeout)
		err := tunnel.Start(sctx)
		cancel()
		if err != nil {
			a := tunnelAdvice(err)
			detail := "Failed"
			if a.Fix == driver.FixTrustHost {
				detail = "Host key not known"
			}
			return fail(stepTunnel, detail, a)
		}
		end(stepTunnel, StepDone, "Open")
	}

	host := cfg.Host
	socket := tunnel == nil && (host == "" || strings.HasPrefix(host, "/"))
	if socket {
		end(stepLookup, StepSkipped, "A local socket")
		end(stepPort, StepSkipped, "A local socket")
		end(stepTLS, StepSkipped, "Not used on a socket")
	} else {
		// The server a name such as an SRV record's stands for is the one
		// the steps reach; logging in still goes through the name.
		probeCfg, how := cfg, ""
		if r, ok := drv.(driver.Resolver); ok && tunnel == nil {
			rctx, cancel := context.WithTimeout(ctx, lookupTimeout)
			if h, p, note, ok := r.Resolve(rctx, cfg); ok {
				host, port, how = h, p, " · "+note
				probeCfg.Host, probeCfg.Port = h, p
				t.Steps[stepPort].Name = fmt.Sprintf("Open port %d", port)
			}
			cancel()
		}
		// Look up the name, unless it is an address already.
		begin(stepLookup)
		addr := net.ParseIP(strings.Trim(host, "[]"))
		if tunnel != nil {
			end(stepLookup, StepSkipped, "Looked up by the SSH server")
		} else if addr != nil {
			end(stepLookup, StepSkipped, "An address, nothing to look up")
		} else {
			lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
			ips, err := net.DefaultResolver.LookupIPAddr(lctx, host)
			cancel()
			if err != nil {
				return fail(stepLookup, lookupFailure(err), lookupAdvice(host, err))
			}
			addr = pickAddr(ips)
			end(stepLookup, StepDone, "Done · "+addr.String()+how)
		}

		begin(stepPort)
		dctx, cancel := context.WithTimeout(ctx, dialTimeout)
		target := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
		var c net.Conn
		var err error
		if tunnel != nil {
			c, err = tunnel.Dial(dctx, "tcp", target)
		} else {
			c, err = (&net.Dialer{}).DialContext(dctx, "tcp", target)
		}
		cancel()
		if err != nil && tunnel != nil {
			return fail(stepPort, "Not reached from the SSH server", driver.Advice{
				Title:  fmt.Sprintf("The SSH server could not reach %s", target),
				Detail: fmt.Sprintf("The tunnel to %s is open, but the database did not answer from there. Check the host and port as the SSH server sees them, such as the database's private address. %s", tunnel.Name(), err),
			})
		}
		if err != nil {
			return fail(stepPort, dialFailure(err), dialAdvice(host, addr, port, err))
		}
		end(stepPort, StepDone, "Open")

		begin(stepTLS)
		prober, canProbe := drv.(driver.Prober)
		switch {
		case cfg.TLS == driver.TLSOff:
			_ = c.Close()
			end(stepTLS, StepSkipped, "Off")
		case !canProbe:
			_ = c.Close()
			end(stepTLS, StepSkipped, "Tested with the login")
		default:
			tctx, cancel := context.WithTimeout(ctx, tlsTimeout)
			state, err := prober.StartTLS(tctx, c, probeCfg)
			cancel()
			_ = c.Close()
			switch {
			case errors.Is(err, driver.ErrTLSNotOffered) && cfg.TLS == driver.TLSPrefer:
				end(stepTLS, StepWarn, "Not offered · logs in without TLS")
			case errors.Is(err, driver.ErrTLSNotOffered):
				return fail(stepTLS, "Not offered", driver.Advice{
					Title:  "The server does not offer TLS",
					Detail: "These settings require TLS, and the server does not support it. Turn on TLS on the server, or choose “If offered” to connect without it.",
					Fix:    driver.FixTLSPrefer,
				})
			case err != nil:
				var adv driver.Advised
				if errors.As(err, &adv) {
					return fail(stepTLS, adv.Advice().Title, adv.Advice())
				}
				return fail(stepTLS, tlsFailure(err), tlsAdvice(host, probeCfg, err))
			default:
				detail := "Done · " + tls.VersionName(state.Version)
				if cfg.TLS != driver.TLSVerify {
					detail += " · certificate not checked"
				}
				end(stepTLS, StepDone, detail)
			}
		}
	}

	begin(stepLogin)
	lctx, cancel := context.WithTimeout(ctx, loginTimeout)
	conn, err := drv.Open(lctx, cfg)
	cancel()
	if err != nil {
		if p, ok := drv.(driver.Prober); ok {
			if a, ok := p.ExplainLogin(err, cfg); ok {
				return fail(stepLogin, a.Title, a)
			}
		}
		return fail(stepLogin, "Failed", driver.Advice{Title: "Could not log in", Detail: err.Error()})
	}
	t.ServerVersion = conn.ServerVersion()
	closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	_ = conn.Close(closeCtx)
	cancelClose()
	end(stepLogin, StepDone, "Done · version "+t.ServerVersion)
	t.OK = true
	return t, nil
}

// diagnoseFile tests a database that is a file on this computer: finding
// the file, then opening it.
func diagnoseFile(ctx context.Context, drv driver.Driver, cfg driver.ConnConfig, onStep func([]TestStep)) ConnTest {
	t := ConnTest{Steps: []TestStep{
		{Name: "Find the file", State: StepWaiting},
		{Name: "Open the database", State: StepWaiting},
	}}
	report := func() {
		if onStep != nil {
			onStep(append([]TestStep(nil), t.Steps...))
		}
	}
	var started time.Time
	begin := func(i int) {
		t.Steps[i].State = StepRunning
		started = time.Now()
		report()
	}
	end := func(i int, st StepState, detail string) {
		t.Steps[i].State, t.Steps[i].Detail = st, detail
		t.Steps[i].Ms = float64(time.Since(started).Microseconds()) / 1000
		report()
	}
	fail := func(i int, detail string, a driver.Advice) ConnTest {
		end(i, StepFailed, detail)
		for j := i + 1; j < len(t.Steps); j++ {
			t.Steps[j].State = StepNotReached
		}
		t.Advice = &a
		report()
		return t
	}

	begin(0)
	name := strings.TrimSpace(cfg.Database)
	if name == "" {
		return fail(0, "No file chosen", driver.Advice{
			Title: "Choose the database file", Detail: "An SQLite database is one file on this computer.", Fix: driver.FixChooseFile,
		})
	}
	path, err := filepath.Abs(driver.ExpandHome(name))
	if err != nil {
		return fail(0, "Failed", driver.Advice{Title: "The path is not valid", Detail: err.Error(), Fix: driver.FixChooseFile})
	}
	st, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fail(0, "No such file", driver.Advice{
			Title:  "There is no file at this path",
			Detail: fmt.Sprintf("Nothing is at %s. Check the path, or choose the file. Rida opens databases that exist; it does not make an empty one.", path),
			Fix:    driver.FixChooseFile,
		})
	case errors.Is(err, os.ErrPermission):
		return fail(0, "Not allowed", driver.Advice{
			Title:  "Rida may not read this folder",
			Detail: fmt.Sprintf("%s. Choosing the file with Choose… lets macOS grant access to it.", err),
			Fix:    driver.FixChooseFile,
		})
	case err != nil:
		return fail(0, "Failed", driver.Advice{Title: "Could not read the file", Detail: err.Error(), Fix: driver.FixChooseFile})
	case st.IsDir():
		return fail(0, "A folder", driver.Advice{Title: "This is a folder", Detail: path + " is a folder. Choose the database file inside it.", Fix: driver.FixChooseFile})
	}
	end(0, StepDone, "Done · "+fileSize(st.Size()))

	begin(1)
	octx, cancel := context.WithTimeout(ctx, loginTimeout)
	conn, err := drv.Open(octx, cfg)
	cancel()
	if err != nil {
		title := "Could not open the database"
		if strings.Contains(err.Error(), "not an SQLite database") {
			title = "This file is not a database"
		}
		return fail(1, "Failed", driver.Advice{Title: title, Detail: err.Error(), Fix: driver.FixChooseFile})
	}
	t.ServerVersion = conn.ServerVersion()
	closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	_ = conn.Close(closeCtx)
	cancelClose()
	end(1, StepDone, "Done · version "+t.ServerVersion)
	t.OK = true
	return t
}

// fileSize writes n bytes as 12 kB or 3.4 MB.
func fileSize(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d bytes", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	v := float64(n) / float64(div)
	if v < 10 {
		return fmt.Sprintf("%.1f %cB", v, "kMGT"[exp])
	}
	return fmt.Sprintf("%.0f %cB", v, "kMGT"[exp])
}

// pickAddr prefers an IPv4 address, which is what most people recognise.
func pickAddr(ips []net.IPAddr) net.IP {
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			return ip.IP
		}
	}
	return ips[0].IP
}

func lookupFailure(err error) string {
	var de *net.DNSError
	if errors.As(err, &de) && de.IsNotFound {
		return "No such host"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("Timed out after %d s", int(lookupTimeout.Seconds()))
	}
	return "Failed"
}

func lookupAdvice(host string, err error) driver.Advice {
	var de *net.DNSError
	if errors.As(err, &de) && de.IsNotFound {
		return driver.Advice{
			Title:  "No host has this name",
			Detail: fmt.Sprintf("“%s” does not resolve to an address. Check the spelling. Some names only resolve inside a company network, so connect to its VPN first.", host),
		}
	}
	return driver.Advice{
		Title:  "Could not look up the host name",
		Detail: "The name server did not answer: " + err.Error() + ". Check your network connection.",
	}
}

func dialFailure(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Refused"
	case isTimeout(err):
		return fmt.Sprintf("Timed out after %d s", int(dialTimeout.Seconds()))
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "No route to the host"
	}
	return "Failed"
}

// tunnelAdvice explains a tunnel that did not open.
func tunnelAdvice(err error) driver.Advice {
	var a driver.Advised
	if errors.As(err, &a) {
		return a.Advice()
	}
	return driver.Advice{Title: "Could not open the SSH tunnel", Detail: err.Error()}
}

func dialAdvice(host string, addr net.IP, port int, err error) driver.Advice {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		if (addr != nil && addr.IsLoopback()) || host == "localhost" {
			return driver.Advice{
				Title:  fmt.Sprintf("Nothing is listening on port %d", port),
				Detail: "This computer refused the connection. Is the database server running, and on this port?",
			}
		}
		return driver.Advice{
			Title:  fmt.Sprintf("Nothing is listening on port %d", port),
			Detail: "The host answered and refused the connection, so it is up but no server listens on this port. Check the port, and that the server listens on this address and not only on localhost.",
		}
	case isTimeout(err):
		a := driver.Advice{Title: fmt.Sprintf("The host did not answer on port %d", port)}
		if addr != nil && addr.IsPrivate() {
			a.Detail = fmt.Sprintf("The address %s is on a private network. Databases like this are usually only reachable through a bastion host or a VPN.", addr)
		} else {
			a.Detail = "A firewall may be dropping the connection, or the host is down. Check that the firewall or security group lets your address in on this port."
		}
		return a
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return driver.Advice{
			Title:  "No route to the host",
			Detail: "This computer has no network path to the address. Connect to the VPN or network the database is on.",
		}
	}
	return driver.Advice{Title: "Could not open the port", Detail: err.Error()}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

// untrusted reports whether err says the certificate's authority is not
// trusted. On macOS, Go asks the system to verify certificates, and the
// system says so in words rather than with UnknownAuthorityError.
func untrusted(err error) bool {
	var ua x509.UnknownAuthorityError
	if errors.As(err, &ua) {
		return true
	}
	var cve *tls.CertificateVerificationError
	return errors.As(err, &cve) && cve.Err != nil && strings.Contains(cve.Err.Error(), "is not trusted")
}

func tlsFailure(err error) string {
	var he x509.HostnameError
	var ce x509.CertificateInvalidError
	switch {
	case untrusted(err):
		return "Certificate not trusted"
	case errors.As(err, &he):
		return "Certificate is for another name"
	case errors.As(err, &ce) && ce.Reason == x509.Expired:
		return "Certificate expired"
	case isTimeout(err):
		return fmt.Sprintf("Timed out after %d s", int(tlsTimeout.Seconds()))
	}
	return "Failed"
}

func tlsAdvice(host string, cfg driver.ConnConfig, err error) driver.Advice {
	var he x509.HostnameError
	var ce x509.CertificateInvalidError
	switch {
	case untrusted(err) && cfg.CAFile != "":
		return driver.Advice{
			Title:  "The CA certificate did not sign it",
			Detail: fmt.Sprintf("The server's certificate is not signed by an authority in %s. Choose the bundle the server's provider gives for this region or instance.", cfg.CAFile),
			Fix:    driver.FixChooseCA,
		}
	case untrusted(err):
		return driver.Advice{
			Title:  "The server's certificate is not trusted",
			Detail: "It is signed by an authority this computer does not trust, often the cloud provider's own. Choose that authority's certificate, such as the provider's CA bundle, or choose Require to encrypt without checking the certificate.",
			Fix:    driver.FixChooseCA,
		}
	case errors.As(err, &he):
		names := strings.Join(he.Certificate.DNSNames, ", ")
		if names == "" {
			names = he.Certificate.Subject.CommonName
		}
		return driver.Advice{
			Title:  "The certificate is for another name",
			Detail: fmt.Sprintf("It names %s, not %s. Connect with a name the certificate lists, or choose Require to encrypt without checking it.", names, host),
			Fix:    driver.FixTLSRequire,
		}
	case errors.As(err, &ce) && ce.Reason == x509.Expired:
		return driver.Advice{
			Title:  "The server's certificate has expired",
			Detail: "Ask whoever runs the server to renew it. Require encrypts without checking it meanwhile.",
			Fix:    driver.FixTLSRequire,
		}
	}
	return driver.Advice{Title: "The TLS handshake failed", Detail: err.Error()}
}
