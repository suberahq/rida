package driver

import "errors"

// LogCursor marks where a read of the server log stopped, to go on from.
// The zero cursor starts near the end of the current file.
type LogCursor struct {
	File   string `json:"file"`
	Offset int64  `json:"offset"`
}

// LogLine is one entry of the server log. Fields the log does not carry
// are empty.
type LogLine struct {
	// Time is as the server wrote it, for example
	// "2026-12-08 14:01:52.118 UTC".
	Time string `json:"time"`
	// Level is the severity: ERROR, WARNING, LOG, FATAL, PANIC, NOTICE,
	// INFO or DEBUG1 to DEBUG5.
	Level       string `json:"level"`
	PID         int64  `json:"pid"`
	User        string `json:"user"`
	Database    string `json:"database"`
	Application string `json:"application"`
	SQLState    string `json:"sqlState"`
	Message     string `json:"message"`
	Detail      string `json:"detail"`
	Hint        string `json:"hint"`
	Context     string `json:"context"`
	Statement   string `json:"statement"`
}

// LogChunk is the lines read from the server log, and where to read on.
type LogChunk struct {
	Lines []LogLine `json:"lines"`
	Next  LogCursor `json:"next"`
	// Format is how the server writes the file: json, csv or text.
	Format string `json:"format"`
	// Rotated is true when the server has moved to a new file since the
	// cursor's; reading starts near the end of the new one.
	Rotated bool `json:"rotated"`
}

var (
	// ErrNoServerLog means the server does not write its log anywhere a
	// connection can read it.
	ErrNoServerLog = errors.New("the server does not write its log to a file")
	// ErrLogAccess means the user may not read the server log.
	ErrLogAccess = errors.New("not allowed to read the server log")
)
