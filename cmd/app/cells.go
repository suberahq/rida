package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// MaxCellFile caps a file read into a binary cell.
const MaxCellFile = 16 << 20

// CellService serves the cell viewers: saving a value to a file, and
// reading a file into a binary value.
type CellService struct{}

// BinaryFile is a file read for a binary cell, as the engine's text for it.
type BinaryFile struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Value string `json:"value"`
}

// SaveValue asks where to save a cell's value and writes it. A binary
// value, written as hex ("\x2550..."), is saved as its bytes. It returns
// the path, or "" when the dialog was cancelled.
func (s *CellService) SaveValue(name, value string, binary bool) (string, error) {
	data := []byte(value)
	if binary {
		var err error
		if data, err = decodeBytea(value); err != nil {
			return "", err
		}
	}
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.SaveFile().
		SetFilename(name).
		SetDirectory(dir).
		CanCreateDirectories(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return path, os.WriteFile(path, data, 0o644)
}

// ReadBinary asks for a file and reads it as a binary value. It returns
// nil when the dialog was cancelled.
func (s *CellService) ReadBinary() (*BinaryFile, error) {
	dir, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Choose a file").
		SetDirectory(dir).
		CanChooseFiles(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return nil, err
	}
	return readBinary(path)
}

func readBinary(path string) (*BinaryFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > MaxCellFile {
		return nil, fmt.Errorf("%s is %d MB; a cell takes files up to %d MB", filepath.Base(path), info.Size()>>20, MaxCellFile>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return &BinaryFile{Name: filepath.Base(path), Size: int64(len(data)), Value: encodeBytea(data)}, nil
}

// decodeBytea reads a binary value as PostgreSQL writes it by default:
// "\x" and two hex digits a byte.
func decodeBytea(v string) ([]byte, error) {
	h, ok := strings.CutPrefix(v, `\x`)
	if !ok {
		return nil, errors.New("this binary value is not written as hex")
	}
	return hex.DecodeString(h)
}

func encodeBytea(data []byte) string { return `\x` + hex.EncodeToString(data) }
