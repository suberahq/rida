package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Approval is a request an agent made, as it was decided: approved,
// rejected or expired. Each connection keeps its own, so the Approvals
// page shows what was decided today after Rida restarts.
type Approval struct {
	ID string `json:"id"`
	// Kind is write or schema.
	Kind         string      `json:"kind"`
	Agent        string      `json:"agent"`
	AgentName    string      `json:"agentName"`
	ConnectionID string      `json:"connectionId"`
	Connection   string      `json:"connection"`
	Environment  Environment `json:"environment"`
	SQL          string      `json:"sql"`
	Reason       string      `json:"reason"`
	// Policy, Rows and DryRun are what the dry run found.
	Policy  string    `json:"policy"`
	Rows    int64     `json:"rows"`
	DryRun  bool      `json:"dryRun"`
	Created time.Time `json:"created"`
	Decided time.Time `json:"decided"`
	// Status is approved, rejected or expired.
	Status  string `json:"status"`
	Outcome string `json:"outcome"`
	// Entry is the history entry of the write it ran, once approved.
	Entry    string `json:"entry,omitempty"`
	UndoFile string `json:"undoFile"`
	// Question is what the user asked the agent; Answer is its reply.
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// maxApprovals is how many decided requests a connection keeps.
const maxApprovals = 1000

// Approvals keeps decided requests, a JSON line each, in one file per
// connection under dir/approvals.
type Approvals struct {
	dir string
	mu  sync.Mutex
}

// NewApprovals keeps decided requests under dir/approvals.
func NewApprovals(dir string) *Approvals {
	return &Approvals{dir: filepath.Join(dir, "approvals")}
}

func (a *Approvals) path(connectionID string) string {
	return filepath.Join(a.dir, idFile(connectionID)+".jsonl")
}

// Add keeps a decided request. A connection's file keeps its latest
// maxApprovals.
func (a *Approvals) Add(r Approval) error {
	if len(r.SQL) > MaxHistorySQL {
		cut := MaxHistorySQL
		for cut > 0 && !utf8Start(r.SQL[cut]) {
			cut--
		}
		r.SQL = r.SQL[:cut] + "…"
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return err
	}
	p := a.path(r.ConnectionID)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return a.trim(p)
}

// trim keeps a file's latest maxApprovals lines.
func (a *Approvals) trim(p string) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) <= maxApprovals {
		return nil
	}
	return writeAtomic(p, []byte(strings.Join(lines[len(lines)-maxApprovals:], "\n")+"\n"))
}

// Since is every connection's requests decided at or after t, newest
// first. A line that cannot be read is skipped.
func (a *Approvals) Since(t time.Time) ([]Approval, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	files, err := filepath.Glob(filepath.Join(a.dir, "*.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []Approval
	for _, p := range files {
		f, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 4<<20)
		for sc.Scan() {
			var r Approval
			if json.Unmarshal(sc.Bytes(), &r) == nil && !r.Decided.Before(t) {
				out = append(out, r)
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out, func(x, y Approval) int { return y.Decided.Compare(x.Decided) })
	return out, nil
}
