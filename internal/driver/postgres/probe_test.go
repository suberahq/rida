package postgres

import (
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestTLSModes(t *testing.T) {
	cfg := driver.ConnConfig{Host: "db.example.com", User: "rida"}
	for _, c := range []struct {
		mode               driver.TLSMode
		tls, verify, plain bool
	}{
		{driver.TLSPrefer, true, false, true},
		{driver.TLSRequire, true, false, false},
		{driver.TLSVerify, true, true, false},
		{driver.TLSOff, false, false, true},
	} {
		cfg.TLS = c.mode
		p, err := connConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		// pgx tries TLS first, then without it as a fallback when allowed.
		hasTLS := p.TLSConfig != nil
		verify := hasTLS && !p.TLSConfig.InsecureSkipVerify
		plain := !hasTLS || len(p.Fallbacks) > 0 && p.Fallbacks[len(p.Fallbacks)-1].TLSConfig == nil
		if hasTLS != c.tls || verify != c.verify || plain != c.plain {
			t.Errorf("%q: tls %v, verify %v, plain fallback %v", c.mode, hasTLS, verify, plain)
		}
	}
	// Options win: the benchmark turns TLS off whatever the mode.
	cfg.TLS, cfg.Options = driver.TLSVerify, map[string]string{"sslmode": "disable"}
	if p, _ := connConfig(cfg); p.TLSConfig != nil {
		t.Error("sslmode in Options did not win")
	}
}
