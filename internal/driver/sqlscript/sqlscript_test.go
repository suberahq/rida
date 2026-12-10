package sqlscript

import (
	"io"
	"strings"
	"testing"
)

func statements(t *testing.T, src string) []string {
	t.Helper()
	sc := New(strings.NewReader(src))
	var out []string
	for {
		st, err := sc.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, st)
	}
}

func TestScript(t *testing.T) {
	got := statements(t, `-- a comment; with a semicolon
/*!40101 SET NAMES utf8mb4 */;
INSERT INTO t VALUES ('a;b', 'it\'s', "x;y", `+"`c;d`"+`); # trailing; comment
/* plain; comment */ SELECT 1;
DELIMITER ;;
CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 'two
lines;'; END;;
DELIMITER ;
SELECT 2 -- end
;`)
	want := []string{
		"/*!40101 SET NAMES utf8mb4 */",
		"INSERT INTO t VALUES ('a;b', 'it\\'s', \"x;y\", `c;d`)",
		"SELECT 1",
		"CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 'two\nlines;'; END",
		"SELECT 2",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d statements: %q", len(got), got)
	}
	for i := range want {
		if strings.TrimSpace(got[i]) != want[i] {
			t.Errorf("statement %d = %q, want %q", i, got[i], want[i])
		}
	}
	if _, err := New(strings.NewReader("SELECT 'open")).Next(); err != ErrOpen {
		t.Errorf("an open quote: %v", err)
	}
}

func TestTuples(t *testing.T) {
	if n := Tuples("INSERT INTO t VALUES (1,'a)'),(2,'(b'),\n(3,NULL)"); n != 3 {
		t.Errorf("tuples = %d", n)
	}
}
