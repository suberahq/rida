package core

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// indexEvery is the spacing of the sparse row index. A window read seeks to
// the nearest indexed row and skips at most indexEvery-1 rows.
const indexEvery = 256

// errSpoolFull is returned by append once the spool reaches its byte limit.
var errSpoolFull = errors.New("result spool is full")

// spool stores a result set in an anonymous temporary file so the process
// holds only a small index in memory however many rows arrive. One goroutine
// appends; any number may read windows of rows that have been flushed.
//
// Format, per row and per cell: uvarint(0) for NULL, otherwise
// uvarint(len+1) followed by the cell's bytes.
type spool struct {
	f        *os.File
	path     string // empty once the file has been unlinked
	w        *bufio.Writer
	ncols    int
	maxBytes int64

	mu          sync.RWMutex
	size        int64   // bytes appended, including buffered ones
	rows        int64   // rows appended
	index       []int64 // byte offset of row i*indexEvery
	flushedSize int64
	flushedRows int64
	closed      bool

	varint [binary.MaxVarintLen64]byte
}

func newSpool(dir string, ncols int, maxBytes int64) (*spool, error) {
	f, err := os.CreateTemp(dir, "rida-result-*")
	if err != nil {
		return nil, fmt.Errorf("create result spool: %w", err)
	}
	s := &spool{f: f, path: f.Name(), w: bufio.NewWriterSize(f, 256<<10), ncols: ncols, maxBytes: maxBytes}
	// Unlink at once where the OS allows it (not Windows), so the file
	// disappears even if the process crashes.
	if os.Remove(s.path) == nil {
		s.path = ""
	}
	return s, nil
}

// append adds one row. Only the writer goroutine calls it.
func (s *spool) append(row [][]byte) error {
	if s.maxBytes > 0 && s.size >= s.maxBytes {
		return errSpoolFull
	}
	var n int64
	for _, cell := range row {
		var l int
		if cell == nil {
			l = binary.PutUvarint(s.varint[:], 0)
		} else {
			l = binary.PutUvarint(s.varint[:], uint64(len(cell))+1)
		}
		if _, err := s.w.Write(s.varint[:l]); err != nil {
			return err
		}
		if _, err := s.w.Write(cell); err != nil {
			return err
		}
		n += int64(l + len(cell))
	}
	s.mu.Lock()
	if s.rows%indexEvery == 0 {
		s.index = append(s.index, s.size)
	}
	s.rows++
	s.size += n
	s.mu.Unlock()
	return nil
}

// flush makes every appended row readable. Only the writer goroutine calls it.
func (s *spool) flush() error {
	if err := s.w.Flush(); err != nil {
		return err
	}
	s.mu.Lock()
	s.flushedRows, s.flushedSize = s.rows, s.size
	s.mu.Unlock()
	return nil
}

// readable is the number of rows a reader can fetch.
func (s *spool) readable() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.flushedRows
}

// read returns up to limit rows starting at offset. A nil cell is NULL.
func (s *spool) read(offset, limit int64) ([][]*string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("result is closed")
	}
	if offset < 0 || limit <= 0 || offset >= s.flushedRows {
		return [][]*string{}, nil
	}
	limit = min(limit, s.flushedRows-offset)
	block := offset / indexEvery
	start := s.index[block]
	end := s.flushedSize
	if next := (offset + limit + indexEvery - 1) / indexEvery; next < int64(len(s.index)) && next*indexEvery <= s.flushedRows {
		end = s.index[next]
	}
	buf := make([]byte, end-start)
	if _, err := s.f.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	skip := offset - block*indexEvery
	out := make([][]*string, 0, limit)
	pos := 0
	for r := int64(0); r < skip+limit; r++ {
		var row []*string
		if r >= skip {
			row = make([]*string, s.ncols)
		}
		for c := 0; c < s.ncols; c++ {
			v, n := binary.Uvarint(buf[pos:])
			if n <= 0 {
				return nil, errors.New("result spool is corrupt")
			}
			pos += n
			if v == 0 {
				continue
			}
			l := int(v - 1)
			if row != nil {
				str := string(buf[pos : pos+l])
				row[c] = &str
			}
			pos += l
		}
		if row != nil {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *spool) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.f.Close()
	if s.path != "" {
		if rerr := os.Remove(s.path); err == nil {
			err = rerr
		}
	}
	return err
}
