package downloader

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/jlaffaye/ftp"
)

type fakeFTP struct {
	lists map[string][]*ftp.Entry
	files map[string]string
	fail  map[string]error
}

func (f *fakeFTP) List(remotePath string) ([]*ftp.Entry, error) {
	if err := f.fail["LIST "+remotePath]; err != nil {
		return nil, err
	}
	return f.lists[remotePath], nil
}

func (f *fakeFTP) Retr(remotePath string) (io.ReadCloser, error) {
	if err := f.fail["RETR "+remotePath]; err != nil {
		return nil, err
	}
	content, ok := f.files[remotePath]
	if !ok {
		return nil, errors.New("missing fake file")
	}
	return io.NopCloser(bytes.NewBufferString(content)), nil
}

func TestDumpDownloadsRecursivelyAndSkipsSameSize(t *testing.T) {
	out := t.TempDir()
	existing := filepath.Join(out, "skip.gcode")
	if err := os.WriteFile(existing, []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeFTP{
		lists: map[string][]*ftp.Entry{
			"/": {
				{Name: "models", Type: ftp.EntryTypeFolder},
				{Name: "skip.gcode", Type: ftp.EntryTypeFile, Size: 4},
			},
			"/models": {
				{Name: "cube.3mf", Type: ftp.EntryTypeFile, Size: 4},
			},
		},
		files: map[string]string{
			"/models/cube.3mf": "cube",
			"/skip.gcode":      "same",
		},
		fail: map[string]error{},
	}

	summary, err := Dump(client, out, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Dump returned error: %v", err)
	}

	if summary.FilesFound != 2 || summary.Downloaded != 1 || summary.Skipped != 1 || summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	got, err := os.ReadFile(filepath.Join(out, "models", "cube.3mf"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "cube" {
		t.Fatalf("downloaded content = %q", string(got))
	}
}

func TestDumpLogsFileErrorAndContinues(t *testing.T) {
	out := t.TempDir()
	client := &fakeFTP{
		lists: map[string][]*ftp.Entry{
			"/": {
				{Name: "bad.3mf", Type: ftp.EntryTypeFile, Size: 3},
				{Name: "good.3mf", Type: ftp.EntryTypeFile, Size: 4},
			},
		},
		files: map[string]string{"/good.3mf": "good"},
		fail:  map[string]error{"RETR /bad.3mf": errors.New("boom")},
	}

	summary, err := Dump(client, out, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Dump returned error: %v", err)
	}

	if summary.FilesFound != 2 || summary.Downloaded != 1 || summary.Skipped != 0 || summary.Failed != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if _, err := os.Stat(filepath.Join(out, "good.3mf")); err != nil {
		t.Fatalf("good file was not downloaded: %v", err)
	}
}

func TestDumpRejectsTraversalEntries(t *testing.T) {
	out := t.TempDir()
	client := &fakeFTP{
		lists: map[string][]*ftp.Entry{
			"/": {
				{Name: "../escape.3mf", Type: ftp.EntryTypeFile, Size: 6},
				{Name: "safe.3mf", Type: ftp.EntryTypeFile, Size: 4},
			},
		},
		files: map[string]string{"/safe.3mf": "safe"},
		fail:  map[string]error{},
	}

	summary, err := Dump(client, out, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Dump returned error: %v", err)
	}
	if summary.FilesFound != 1 || summary.Downloaded != 1 || summary.Failed != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if _, err := os.Stat(filepath.Join(out, "..", "escape.3mf")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("escape file exists or stat failed unexpectedly: %v", err)
	}
}

func TestDumpReturnsFatalErrorWhenRootListFails(t *testing.T) {
	out := t.TempDir()
	client := &fakeFTP{
		lists: map[string][]*ftp.Entry{},
		files: map[string]string{},
		fail:  map[string]error{"LIST /": errors.New("root unavailable")},
	}

	_, err := Dump(client, out, log.New(io.Discard, "", 0))
	if err == nil {
		t.Fatal("expected error")
	}
}
