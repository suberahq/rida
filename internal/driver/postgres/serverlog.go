package postgres

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/suberahq/rida/internal/driver"
)

// logTail is how much of the log a read without a cursor starts with.
const logTail = 256 << 10

// ServerLog reads the file the server is logging to, preferring its JSON
// log, then CSV, then plain text. It needs a superuser, or EXECUTE on
// pg_current_logfile, pg_stat_file and pg_read_binary_file.
func (c *pgConn) ServerLog(ctx context.Context, cur driver.LogCursor, maxBytes int64) (driver.LogChunk, error) {
	var jsonFile, csvFile, textFile *string
	err := c.conn.QueryRow(ctx,
		`SELECT pg_current_logfile('jsonlog'), pg_current_logfile('csvlog'), pg_current_logfile('stderr')`,
	).Scan(&jsonFile, &csvFile, &textFile)
	if err != nil {
		return driver.LogChunk{}, logErr(err)
	}
	var file, format string
	switch {
	case jsonFile != nil:
		file, format = *jsonFile, "json"
	case csvFile != nil:
		file, format = *csvFile, "csv"
	case textFile != nil:
		file, format = *textFile, "text"
	default:
		return driver.LogChunk{}, fmt.Errorf("%w: turn on logging_collector, ideally with log_destination including jsonlog", driver.ErrNoServerLog)
	}

	var size int64
	if err := c.conn.QueryRow(ctx, `SELECT size FROM pg_stat_file($1)`, file).Scan(&size); err != nil {
		return driver.LogChunk{}, logErr(err)
	}
	chunk := driver.LogChunk{Format: format}
	start := cur.Offset
	partial := false
	if cur.File != file || start > size {
		// A new file, or the first read, or a file cut short: start near the end.
		chunk.Rotated = cur.File != ""
		start = max(0, size-logTail)
		partial = start > 0
	}
	n := min(size-start, maxBytes)
	chunk.Next = driver.LogCursor{File: file, Offset: start}
	if n <= 0 {
		return chunk, nil
	}
	var data []byte
	if err := c.conn.QueryRow(ctx, `SELECT pg_read_binary_file($1, $2, $3)`, file, start, n).Scan(&data); err != nil {
		return driver.LogChunk{}, logErr(err)
	}
	if partial {
		// Starting mid-file, the first line is likely cut; skip it.
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return chunk, nil
		}
		data = data[i+1:]
		start += int64(i + 1)
	}
	var used int
	switch format {
	case "json":
		chunk.Lines, used = parseJSONLog(data)
	case "csv":
		chunk.Lines, used = parseCSVLog(data)
	default:
		chunk.Lines, used = parseTextLog(data)
	}
	// A single entry longer than a whole read can never complete; skip it.
	if used == 0 && int64(len(data)) >= maxBytes {
		used = len(data)
	}
	chunk.Next.Offset = start + int64(used)
	return chunk, nil
}

func logErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42501" {
		return fmt.Errorf("%w: it needs a superuser, or EXECUTE on pg_current_logfile, pg_stat_file and pg_read_binary_file (%s)",
			driver.ErrLogAccess, pgErr.Message)
	}
	return err
}

// completeLines is data up to and including its last newline.
func completeLines(data []byte) []byte {
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil
	}
	return data[:i+1]
}

// parseJSONLog reads jsonlog lines, one entry per line. It returns the
// entries and how many bytes of whole lines it read.
func parseJSONLog(data []byte) ([]driver.LogLine, int) {
	whole := completeLines(data)
	var out []driver.LogLine
	for _, line := range bytes.Split(whole, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e struct {
			Timestamp   string `json:"timestamp"`
			User        string `json:"user"`
			DBName      string `json:"dbname"`
			PID         int64  `json:"pid"`
			Severity    string `json:"error_severity"`
			StateCode   string `json:"state_code"`
			Message     string `json:"message"`
			Detail      string `json:"detail"`
			Hint        string `json:"hint"`
			Context     string `json:"context"`
			Statement   string `json:"statement"`
			Application string `json:"application_name"`
		}
		if json.Unmarshal(line, &e) != nil {
			out = append(out, driver.LogLine{Message: string(line)})
			continue
		}
		out = append(out, driver.LogLine{
			Time: e.Timestamp, Level: e.Severity, PID: e.PID, User: e.User, Database: e.DBName,
			Application: e.Application, SQLState: e.StateCode, Message: e.Message, Detail: e.Detail,
			Hint: e.Hint, Context: e.Context, Statement: e.Statement,
		})
	}
	return out, len(whole)
}

// parseCSVLog reads csvlog records, whose quoted fields may span lines. A
// record cut off at the end of data is left for the next read.
func parseCSVLog(data []byte) ([]driver.LogLine, int) {
	whole := completeLines(data)
	r := csv.NewReader(bytes.NewReader(whole))
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	var out []driver.LogLine
	used := 0
	for {
		rec, err := r.Read()
		if err != nil {
			// io.EOF, or a record whose closing quote is in the next read.
			break
		}
		used = int(r.InputOffset())
		f := func(i int) string {
			if i < len(rec) {
				return rec[i]
			}
			return ""
		}
		pid, _ := strconv.ParseInt(f(3), 10, 64)
		out = append(out, driver.LogLine{
			Time: f(0), User: f(1), Database: f(2), PID: pid, Level: f(11), SQLState: f(12),
			Message: f(13), Detail: f(14), Hint: f(15), Context: f(18), Statement: f(19), Application: f(22),
		})
	}
	return out, used
}

// textLine matches a plain-text log line: an optional time, an optional
// [pid], anything else log_line_prefix adds, then "LEVEL:  message".
var textLine = regexp.MustCompile(
	`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d(?:\.\d+)?(?: [A-Za-z+\-0-9]+)?)?\s*(?:\[(\d+)\])?.*?\b(DEBUG[1-5]?|INFO|NOTICE|WARNING|ERROR|LOG|FATAL|PANIC|DETAIL|HINT|CONTEXT|STATEMENT|QUERY|LOCATION):  (.*)$`)

// parseTextLog reads the plain-text log. DETAIL, HINT, CONTEXT and
// STATEMENT lines join the entry before them, as do lines starting with a
// tab, which continue a message.
func parseTextLog(data []byte) ([]driver.LogLine, int) {
	whole := completeLines(data)
	var out []driver.LogLine
	// field is what a continuation line extends.
	var field *string
	for _, raw := range strings.Split(strings.TrimSuffix(string(whole), "\n"), "\n") {
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "\t") && field != nil {
			*field += "\n" + strings.TrimPrefix(raw, "\t")
			continue
		}
		m := textLine.FindStringSubmatch(raw)
		if m == nil {
			out = append(out, driver.LogLine{Message: raw})
			field = &out[len(out)-1].Message
			continue
		}
		level, text := m[3], m[4]
		if len(out) > 0 {
			last := &out[len(out)-1]
			switch level {
			case "DETAIL":
				last.Detail, field = text, &last.Detail
				continue
			case "HINT":
				last.Hint, field = text, &last.Hint
				continue
			case "CONTEXT":
				last.Context, field = text, &last.Context
				continue
			case "STATEMENT", "QUERY":
				last.Statement, field = text, &last.Statement
				continue
			case "LOCATION":
				field = nil
				continue
			}
		}
		pid, _ := strconv.ParseInt(m[2], 10, 64)
		out = append(out, driver.LogLine{Time: m[1], Level: level, PID: pid, Message: text})
		field = &out[len(out)-1].Message
	}
	return out, len(whole)
}
