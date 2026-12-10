package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func copyJob(dir, name string, copyErr, checkErr error) EngineJob {
	return EngineJob{
		Options: Options{Format: FormatCopy, Dir: dir, FileName: name, Verify: true},
		Meta:    Meta{Connection: "notes", Database: "notes.db", Tool: "SQLite 3.50"},
		Write: func(_ context.Context, path string, progress func(Progress)) error {
			if err := os.WriteFile(path, []byte("SQLite format 3\x00 pages"), 0o600); err != nil {
				return err
			}
			progress(Progress{Bytes: 22})
			return copyErr
		},
		Check: func(context.Context, string) error { return checkErr },
	}
}

func TestRunEngine(t *testing.T) {
	dir := t.TempDir()
	var stages []Stage
	res, err := RunEngine(context.Background(), copyJob(dir, "notes_1.db", nil, nil), func(p Progress) { stages = append(stages, p.Stage) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Info.Format != FormatCopy || res.Info.Meta == nil || res.Info.Meta.Verified != VerifyPassed || res.Warning != "" {
		t.Errorf("result = %+v, meta %+v", res, res.Info.Meta)
	}
	if stages[len(stages)-1] != StageVerifying {
		t.Errorf("stages = %v", stages)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes_1.db"+partSuffix)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the partial file is left behind")
	}

	// A copy ends as the engine's files do; its record makes it a backup.
	if err := os.WriteFile(filepath.Join(dir, "other.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "notes_1.db" || list[0].Format != FormatCopy {
		t.Errorf("List = %+v", list)
	}

	if _, err := RunEngine(context.Background(), copyJob(dir, "notes_1.db", nil, nil), func(Progress) {}); !errors.Is(err, ErrExists) {
		t.Errorf("a name taken: %v", err)
	}
	res, err = RunEngine(context.Background(), copyJob(dir, "notes_2.db", nil, errors.New("page 3 is damaged")), func(Progress) {})
	if err != nil || res.Info.Meta.Verified != VerifyFailed || res.Warning == "" {
		t.Errorf("a failed check: %v, %+v", err, res)
	}
}

func TestRunEngineFailed(t *testing.T) {
	dir := t.TempDir()
	if _, err := RunEngine(context.Background(), copyJob(dir, "notes.db", errors.New("disk full"), nil), func(Progress) {}); err == nil {
		t.Fatal("no error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RunEngine(ctx, copyJob(dir, "notes2.db", context.Canceled, nil), func(Progress) {}); !errors.Is(err, ErrCancelled) {
		t.Errorf("stopped: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}
