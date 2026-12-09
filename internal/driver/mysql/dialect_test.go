package mysql

import (
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestConfigSSLMode(t *testing.T) {
	for mode, off := range map[string]bool{"DISABLED": true, "REQUIRED": false, "": false} {
		c, err := config(driver.ConnConfig{Host: "db", Options: map[string]string{"ssl-mode": mode}})
		if err != nil {
			t.Fatal(err)
		}
		if (c.TLS == nil) != off {
			t.Errorf("ssl-mode %q: TLS %v", mode, c.TLS)
		}
		if mode == "REQUIRED" && c.AllowFallbackToPlaintext {
			t.Error("REQUIRED falls back to plain text")
		}
	}
	if c, _ := config(driver.ConnConfig{Host: "db"}); c.Addr != "db:3306" || !c.AllowFallbackToPlaintext {
		t.Errorf("defaults %+v", c)
	}
}

func TestEnumValues(t *testing.T) {
	got := enumValues(`enum('a','it''s','b,c')`)
	if len(got) != 3 || got[1] != "it's" || got[2] != "b,c" {
		t.Errorf("%q", got)
	}
	if enumValues("int") != nil {
		t.Error("int has values")
	}
}

func TestVerbAndFiles(t *testing.T) {
	for q, v := range map[string]string{"/* x */ select 1": "SELECT", "# note\nSHOW TABLES": "SHOW", "(SELECT 1)": "SELECT", "-- a\n  desc t": "DESC"} {
		if got := verb(q); got != v {
			t.Errorf("%q: %q", q, got)
		}
	}
	if !writesFile("select 1 into outfile '/x'") || writesFile("select 1") {
		t.Error("writesFile")
	}
}
