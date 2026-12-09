package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// SizePoint is a database's size when its health was checked.
type SizePoint struct {
	At    time.Time `json:"at"`
	Bytes int64     `json:"bytes"`
}

// DatabaseSizes keeps each connection's database size over time, from the
// health checks, in a file of its own: health/<connection id>.json. It
// holds sizes only, no names or values.
type DatabaseSizes struct {
	dir string
	mu  sync.Mutex
}

const (
	// maxSizePoints bounds a connection's file: a year at one a day.
	maxSizePoints = 400
	// sizeEvery is how often a new point is kept; checks in between
	// replace the last one.
	sizeEvery = 6 * time.Hour
)

// NewDatabaseSizes keeps sizes under dir/health.
func NewDatabaseSizes(dir string) *DatabaseSizes {
	return &DatabaseSizes{dir: filepath.Join(dir, "health")}
}

func (d *DatabaseSizes) path(connectionID string) string {
	return filepath.Join(d.dir, idFile(connectionID)+".json")
}

func (d *DatabaseSizes) load(connectionID string) ([]SizePoint, error) {
	b, err := os.ReadFile(d.path(connectionID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pts []SizePoint
	if json.Unmarshal(b, &pts) != nil {
		// A damaged file loses the trend, nothing else.
		return nil, nil
	}
	return pts, nil
}

// Add records the connection's database size at at, and returns the point
// to compare it with: the oldest within the last week, or nil when there
// is none older than an hour.
func (d *DatabaseSizes) Add(connectionID string, at time.Time, bytes int64) (*SizePoint, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	pts, err := d.load(connectionID)
	if err != nil {
		return nil, err
	}
	at = at.UTC()
	var base *SizePoint
	for i := range pts {
		if p := pts[i]; at.Sub(p.At) <= 7*24*time.Hour && at.Sub(p.At) >= time.Hour {
			base = &p
			break
		}
	}
	if n := len(pts); n > 0 && at.Sub(pts[n-1].At) < sizeEvery && n > 1 && at.Sub(pts[n-2].At) < sizeEvery {
		pts[n-1] = SizePoint{At: at, Bytes: bytes}
	} else {
		pts = append(pts, SizePoint{At: at, Bytes: bytes})
	}
	if len(pts) > maxSizePoints {
		pts = pts[len(pts)-maxSizePoints:]
	}
	b, err := json.Marshal(pts)
	if err != nil {
		return base, err
	}
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return base, err
	}
	tmp := d.path(connectionID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return base, err
	}
	return base, os.Rename(tmp, d.path(connectionID))
}
