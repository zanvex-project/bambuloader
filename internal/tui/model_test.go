package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
)

func TestViewFitsWindowsTerminalWidth(t *testing.T) {
	m := newModel(Config{
		Version:  "v1.0.0",
		Addr:     "192.168.11.169:990",
		User:     "bblp",
		Protocol: "FTPS (Implicit TLS)",
	}, nil, nil, func() {})

	m.width = 108
	m.height = 29
	m.status = "Downloading"
	m.filesFound = 2183
	m.downloaded = 11
	m.skipped = 707
	m.failed = 0
	m.directories = 26
	m.totalBytes = 18_320_000_000
	m.doneBytes = 1_300_000_000
	m.currentPath = "/ipcam/ipcam-record_2026-05-24_01-54-47.8.avi"
	m.currentBytes = 55_050_000
	m.currentTotal = 129_030_000
	m.currentSpeed = 273_810
	m.now = m.start.Add(16*time.Minute + 57*time.Second)

	for i := 0; i < 20; i++ {
		m.addLog("*", "Skipped image/39805196061.png (same size)", warnSt)
	}
	m.addLog("v", "Downloaded ipcam/ipcam-record_2026-05-24_01-14-33.7.avi", okSt)

	view := m.View()
	for i, line := range strings.Split(view, "\n") {
		if got := lipgloss.Width(line); got > m.width {
			t.Fatalf("line %d width = %d, want <= %d: %q", i+1, got, m.width, line)
		}
	}
	if strings.ContainsRune(view, '\uFFFD') {
		t.Fatalf("view contains replacement character: %q", view)
	}
	if strings.Contains(view, "â") {
		t.Fatalf("view contains mojibake marker: %q", view)
	}
}
