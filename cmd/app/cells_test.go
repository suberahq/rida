package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBytea(t *testing.T) {
	data := []byte("%PDF-1.7\n\x00\xff")
	v := encodeBytea(data)
	if v != `\x255044462d312e370a00ff` {
		t.Errorf("encoded %q", v)
	}
	back, err := decodeBytea(v)
	if err != nil || string(back) != string(data) {
		t.Errorf("decoded %q, %v", back, err)
	}
	if _, err := decodeBytea("plain"); err == nil {
		t.Error("decoded a value without the hex prefix")
	}
	if _, err := decodeBytea(`\xzz`); err == nil {
		t.Error("decoded bad hex")
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "receipt.pdf")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := readBinary(p)
	if err != nil || f.Name != "receipt.pdf" || f.Size != int64(len(data)) || f.Value != v {
		t.Errorf("read %+v, %v", f, err)
	}
	big := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(big, make([]byte, MaxCellFile+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBinary(big); err == nil || !strings.Contains(err.Error(), "up to 16 MB") {
		t.Errorf("a file too big: %v", err)
	}
}
