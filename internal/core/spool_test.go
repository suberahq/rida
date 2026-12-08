package core

import (
	"errors"
	"fmt"
	"testing"
)

func cellRow(i int) [][]byte {
	row := [][]byte{[]byte(fmt.Sprint(i)), []byte(fmt.Sprintf("name %d", i)), nil, {}}
	if i%5 == 0 {
		row[1] = nil
	}
	return row
}

func newTestSpool(t *testing.T, maxBytes int64) *spool {
	t.Helper()
	s, err := newSpool(t.TempDir(), 4, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.close() })
	return s
}

func TestSpoolWindows(t *testing.T) {
	s := newTestSpool(t, 0)
	const n = 3*indexEvery + 17
	for i := range n {
		if err := s.append(cellRow(i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.readable(); got != 0 {
		t.Fatalf("readable before flush = %d, want 0", got)
	}
	if err := s.flush(); err != nil {
		t.Fatal(err)
	}

	for _, w := range []struct{ off, lim, want int64 }{
		{0, 10, 10},
		{indexEvery - 3, 10, 10}, // crosses an index boundary
		{indexEvery, indexEvery, indexEvery},
		{n - 5, 100, 5}, // clipped at the end
		{0, n, n},
		{n, 10, 0},
		{-1, 10, 0},
	} {
		rows, err := s.read(w.off, w.lim)
		if err != nil {
			t.Fatalf("read(%d, %d): %v", w.off, w.lim, err)
		}
		if int64(len(rows)) != w.want {
			t.Fatalf("read(%d, %d) returned %d rows, want %d", w.off, w.lim, len(rows), w.want)
		}
		for j, row := range rows {
			i := int(w.off) + j
			want := cellRow(i)
			for c := range want {
				if (want[c] == nil) != (row[c] == nil) {
					t.Fatalf("row %d col %d: null mismatch", i, c)
				}
				if row[c] != nil && *row[c] != string(want[c]) {
					t.Fatalf("row %d col %d = %q, want %q", i, c, *row[c], want[c])
				}
			}
		}
	}
}

func TestSpoolReadsOnlyFlushedRows(t *testing.T) {
	s := newTestSpool(t, 0)
	for i := range 10 {
		_ = s.append(cellRow(i))
	}
	_ = s.flush()
	for i := 10; i < 20; i++ {
		_ = s.append(cellRow(i))
	}
	rows, err := s.read(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 {
		t.Fatalf("got %d rows, want the 10 flushed ones", len(rows))
	}
}

func TestSpoolLimit(t *testing.T) {
	s := newTestSpool(t, 1024)
	var err error
	appended := 0
	for i := 0; i < 10000 && err == nil; i++ {
		if err = s.append(cellRow(i)); err == nil {
			appended++
		}
	}
	if !errors.Is(err, errSpoolFull) {
		t.Fatalf("err = %v, want errSpoolFull", err)
	}
	if appended == 0 || appended == 10000 {
		t.Fatalf("appended %d rows before the limit", appended)
	}
}

func TestSpoolClosed(t *testing.T) {
	s := newTestSpool(t, 0)
	_ = s.append(cellRow(1))
	_ = s.flush()
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.read(0, 1); err == nil {
		t.Fatal("read after close succeeded")
	}
}
