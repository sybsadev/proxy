package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingLogKeepsNewestFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "proxy.jsonl")
	writer, err := openRotatingLog(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	logger := slog.New(slog.NewJSONHandler(writer, nil))

	// Лимит в один байт заставляет ротировать файл перед каждой новой записью.
	for i := 1; i <= 6; i++ {
		logger.Info("test event", "sequence", i)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	for index, name := range []string{path, path + ".1", path + ".2", path + ".3"} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf(`"sequence":%d`, 6-index)
		if !strings.Contains(string(content), want) || strings.Count(string(content), "\n") != 1 {
			t.Errorf("%s = %q, want one line containing %s", name, content, want)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("got %d files, want one active file and three archives", len(files))
	}
}

func TestRotatingLogAppendsAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "proxy.jsonl")
	for _, record := range []string{"first\n", "second\n"} {
		writer, err := openRotatingLog(path, 1024)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := writer.Write([]byte(record))
		closeErr := writer.Close()
		if writeErr != nil || closeErr != nil {
			t.Fatalf("write: %v, close: %v", writeErr, closeErr)
		}
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "first\nsecond\n" {
		t.Fatalf("file = %q, want both records in order", content)
	}
}
