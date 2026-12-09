package mssql

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	mssql "github.com/microsoft/go-mssqldb"
)

// decimalTypes are the types the library hands over as their digits.
var decimalTypes = map[string]bool{"decimal": true, "numeric": true, "money": true, "smallmoney": true}

// text is a value as display text; nil is NULL. Binary data is hex with a
// \x in front, as PostgreSQL shows bytea; a bit is 1 or 0, as SQL Server
// shows it; times are as SQL Server writes them, to their precision.
func text(v any, typ string) []byte {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return strconv.AppendInt(nil, x, 10)
	case bool:
		if x {
			return []byte("1")
		}
		return []byte("0")
	case float64:
		if typ == "real" {
			return strconv.AppendFloat(nil, x, 'g', -1, 32)
		}
		return strconv.AppendFloat(nil, x, 'g', -1, 64)
	case string:
		return []byte(x)
	case []byte:
		switch {
		case decimalTypes[typ]:
			return append([]byte{}, x...)
		case typ == "uniqueidentifier":
			var u mssql.UniqueIdentifier
			if u.Scan(x) == nil {
				return []byte(u.String())
			}
		}
		const digits = "0123456789abcdef"
		out := make([]byte, 2, 2+2*len(x))
		out[0], out[1] = '\\', 'x'
		for _, b := range x {
			out = append(out, digits[b>>4], digits[b&15])
		}
		return out
	case time.Time:
		switch typ {
		case "date":
			return []byte(x.Format("2006-01-02"))
		case "time":
			return []byte(x.Format("15:04:05.9999999"))
		case "datetimeoffset":
			return []byte(x.Format("2006-01-02 15:04:05.9999999 -07:00"))
		case "smalldatetime":
			return []byte(x.Format("2006-01-02 15:04"))
		case "datetime":
			return []byte(x.Format("2006-01-02 15:04:05.999"))
		}
		return []byte(x.Format("2006-01-02 15:04:05.9999999"))
	}
	return fmt.Append(nil, v)
}

// writes are the words of statements that change data, schema, settings
// or the server, or that reach outside it. A read-only statement holds
// none of them outside strings, quoted names and comments; T-SQL reserves
// each, so none is a bare name.
var writes = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|MERGE|INTO|EXEC|EXECUTE|CREATE|ALTER|DROP|TRUNCATE|GRANT|REVOKE|DENY|` +
	`BACKUP|RESTORE|DBCC|KILL|SHUTDOWN|RECONFIGURE|BULK|OPENROWSET|OPENDATASOURCE|OPENQUERY|SET|USE|DECLARE|BEGIN|COMMIT|ROLLBACK|SAVE|` +
	`WRITETEXT|UPDATETEXT|CHECKPOINT|SETUSER|EXTERNAL)\b`)

// readVerbs are the statements a read-only batch may begin with.
var readVerbs = map[string]bool{"SELECT": true, "WITH": true}

// onlyReads refuses a batch that may write, or do anything but read.
func onlyReads(query string) error {
	v := verb(query)
	if !readVerbs[v] {
		if v == "" {
			return fmt.Errorf("there is no statement to run")
		}
		return fmt.Errorf("only a statement that reads may run here, not %s", v)
	}
	if m := writes.FindString(unquoted(query)); m != "" {
		return fmt.Errorf("only a statement that reads may run here: it holds %s", strings.ToUpper(m))
	}
	return nil
}

// unquoted is a statement without its comments, strings and quoted names.
func unquoted(query string) string {
	q := stripComments(query)
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		switch q[i] {
		case '\'', '"', '[':
			end := q[i]
			if end == '[' {
				end = ']'
			}
			j := i + 1
			for j < len(q) {
				if q[j] == end {
					if j+1 < len(q) && q[j+1] == end {
						j += 2
						continue
					}
					break
				}
				j++
			}
			b.WriteString(" x ")
			i = j
		default:
			b.WriteByte(q[i])
		}
	}
	return b.String()
}
