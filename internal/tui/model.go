package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"bambuloader/internal/downloader"
)

type Config struct {
	Version  string
	Addr     string
	User     string
	Protocol string
}

type StartFunc func(context.Context, chan<- downloader.Event) (downloader.Summary, error)

type Result struct {
	Summary downloader.Summary
	Err     error
}

func Run(parent context.Context, cfg Config, start StartFunc) (downloader.Summary, error) {
	ctx, cancel := context.WithCancel(parent)
	events := make(chan downloader.Event, 256)
	results := make(chan Result, 1)

	go func() {
		summary, err := start(ctx, events)
		results <- Result{Summary: summary, Err: err}
		close(events)
	}()

	m := newModel(cfg, events, results, cancel)
	finalModel, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	cancel()
	if err != nil {
		return downloader.Summary{}, err
	}

	model, ok := finalModel.(model)
	if !ok {
		return downloader.Summary{}, errors.New("unexpected Bubble Tea model")
	}
	if model.resultReceived {
		return model.result.Summary, model.result.Err
	}
	return model.summary, context.Canceled
}

type model struct {
	cfg            Config
	events         <-chan downloader.Event
	results        <-chan Result
	cancel         context.CancelFunc
	result         Result
	resultReceived bool

	width  int
	height int
	now    time.Time
	start  time.Time

	status        string
	filesFound    int
	directories   int
	downloaded    int
	skipped       int
	failed        int
	totalBytes    uint64
	doneBytes     uint64
	currentPath   string
	currentBytes  uint64
	currentTotal  uint64
	currentSpeed  float64
	lastSpeedTime time.Time
	lastSpeedByte uint64
	summary       downloader.Summary
	logs          []activityLine
}

type activityLine struct {
	at    time.Time
	mark  string
	text  string
	style lipgloss.Style
}

type eventMsg downloader.Event
type resultMsg Result
type eventsClosedMsg struct{}
type tickMsg time.Time

var (
	cyan    = lipgloss.Color("#00D7FF")
	green   = lipgloss.Color("#2CFF4A")
	yellow  = lipgloss.Color("#FFD700")
	red     = lipgloss.Color("#FF4B55")
	white   = lipgloss.Color("#F2F2F2")
	muted   = lipgloss.Color("#8A8A8A")
	border  = lipgloss.Color("#4A4A4A")
	black   = lipgloss.Color("#050707")
	titleSt = lipgloss.NewStyle().Foreground(cyan)
	okSt    = lipgloss.NewStyle().Foreground(green)
	warnSt  = lipgloss.NewStyle().Foreground(yellow)
	badSt   = lipgloss.NewStyle().Foreground(red)
	textSt  = lipgloss.NewStyle().Foreground(white)
	mutedSt = lipgloss.NewStyle().Foreground(muted)
)

func newModel(cfg Config, events <-chan downloader.Event, results <-chan Result, cancel context.CancelFunc) model {
	now := time.Now()
	m := model{
		cfg:     cfg,
		events:  events,
		results: results,
		cancel:  cancel,
		width:   120,
		height:  36,
		now:     now,
		start:   now,
		status:  "Connected",
	}
	m.addLog("v", "Connected to "+cfg.Addr, okSt)
	m.addLog("v", "TLS session established", okSt)
	if cfg.User != "" {
		m.addLog("v", "Logged in as "+cfg.User, okSt)
	}
	return m
}

func (m model) Init() tea.Cmd {
	return tea.Batch(waitEvent(m.events), waitResult(m.results), tick())
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil
	case tea.KeyMsg:
		switch strings.ToLower(msg.String()) {
		case "q", "ctrl+c":
			m.status = "Cancelling"
			m.cancel()
			return m, tea.Quit
		}
	case eventMsg:
		m.applyEvent(downloader.Event(msg))
		return m, waitEvent(m.events)
	case eventsClosedMsg:
		return m, nil
	case resultMsg:
		m.result = Result(msg)
		m.resultReceived = true
		m.summary = msg.Summary
		if msg.Err != nil {
			m.status = "Failed"
		} else {
			m.status = "Complete"
		}
		return m, tea.Quit
	case tickMsg:
		m.now = time.Time(msg)
		return m, tick()
	}
	return m, nil
}

func (m model) View() string {
	w := clamp(m.width, 80, 180)
	inner := w - 4
	panelHeight := clamp(m.height-21, 8, 14)
	lines := []string{
		m.header(inner),
		sep(inner),
		m.statusRow(inner),
		sep(inner),
		m.totalProgress(inner),
		sep(inner),
		m.currentFile(inner),
		sep(inner),
		m.bottomPanels(inner, panelHeight),
		sep(inner),
		m.footer(inner),
	}

	content := strings.Join(lines, "\n")
	return lipgloss.NewStyle().
		Width(w-2).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(border).
		Background(black).
		Foreground(white).
		Padding(0, 1).
		Render(content)
}

func (m *model) applyEvent(event downloader.Event) {
	if !event.Time.IsZero() {
		m.now = event.Time
	}
	if event.FilesFound > 0 {
		m.filesFound = event.FilesFound
	}
	m.directories = max(m.directories, event.Directories)
	m.downloaded = max(m.downloaded, event.Downloaded)
	m.skipped = max(m.skipped, event.Skipped)
	m.failed = max(m.failed, event.Failed)
	if event.TotalBytes > 0 {
		m.totalBytes = event.TotalBytes
	}
	if event.DoneBytes > m.doneBytes {
		m.doneBytes = event.DoneBytes
	}

	switch event.Kind {
	case downloader.EventStatus:
		m.status = nonEmpty(event.Message, m.status)
	case downloader.EventListStart:
		m.status = "Scanning"
		m.addLog(">", "Listing "+nonEmpty(event.Path, "/"), titleSt)
	case downloader.EventScanDone:
		m.status = "Downloading"
		m.addLog("v", fmt.Sprintf("Found %d files in %d directories", m.filesFound, m.directories), okSt)
	case downloader.EventFileStart:
		m.currentPath = event.Path
		m.currentBytes = 0
		m.currentTotal = event.CurrentTotal
		m.currentSpeed = 0
		m.lastSpeedTime = event.Time
		m.lastSpeedByte = 0
	case downloader.EventFileProgress:
		if event.Path != "" {
			m.currentPath = event.Path
		}
		m.currentBytes = event.CurrentBytes
		m.currentTotal = event.CurrentTotal
		if !m.lastSpeedTime.IsZero() && event.Time.After(m.lastSpeedTime) {
			deltaBytes := float64(event.CurrentBytes - m.lastSpeedByte)
			deltaSeconds := event.Time.Sub(m.lastSpeedTime).Seconds()
			if deltaSeconds > 0 {
				m.currentSpeed = deltaBytes / deltaSeconds
			}
		}
		m.lastSpeedTime = event.Time
		m.lastSpeedByte = event.CurrentBytes
	case downloader.EventFileDone:
		m.addLog("v", "Downloaded "+strings.TrimPrefix(event.Path, "/"), okSt)
	case downloader.EventFileSkipped:
		m.addLog("*", "Skipped "+strings.TrimPrefix(event.Path, "/")+" (same size)", warnSt)
	case downloader.EventFileFailed:
		m.addLog("!", "Failed "+strings.TrimPrefix(event.Path, "/")+" ("+event.Message+")", badSt)
	case downloader.EventDone:
		m.status = "Complete"
		m.addLog("v", "Dump complete", okSt)
	}
}

func (m model) header(w int) string {
	left := titleSt.Render("bambu-ftps-dump") + " " + textSt.Render("v1.0.0")
	if m.cfg.Version != "" {
		left = titleSt.Render("bambu-ftps-dump") + " " + textSt.Render(m.cfg.Version)
	}
	mid := okSt.Render(nonEmpty(m.cfg.Protocol, "FTPS (Implicit TLS)"))
	right := titleSt.Render(formatDuration(m.now.Sub(m.start)))
	return joinColumns(w, left, mid, textSt.Render(m.cfg.Addr), right)
}

func (m model) statusRow(w int) string {
	processed := m.downloaded + m.skipped + m.failed
	pct := percent(uint64(processed), uint64(max(m.filesFound, 1)))
	parts := []string{
		titleSt.Render("STATUS:") + "  " + statusStyle(m.status).Render(m.status),
		titleSt.Render("FILES:") + fmt.Sprintf("  %d/%d (%d%%)", processed, m.filesFound, pct),
		okSt.Render("DOWNLOADED:") + fmt.Sprintf(" %d", m.downloaded),
		warnSt.Render("SKIPPED:") + fmt.Sprintf(" %d", m.skipped),
		badSt.Render("FAILED:") + fmt.Sprintf(" %d", m.failed),
	}
	return spaced(parts, "   |   ", w)
}

func (m model) totalProgress(w int) string {
	pct := progress(m.doneBytes, m.totalBytes)
	barWidth := max(w-7, 10)
	line1 := fit(titleSt.Render("TOTAL PROGRESS"), w)
	line2 := fit(bar(barWidth, pct, okSt)+"  "+okSt.Render(fmt.Sprintf("%d%%", int(math.Round(pct*100)))), w)
	speed := m.avgSpeed()
	eta := etaString(m.totalBytes, m.doneBytes, speed)
	line3 := joinColumns(w, formatBytes(m.doneBytes)+" / "+formatBytes(m.totalBytes), formatBytesPerSecond(speed), "ETA: "+eta)
	return strings.Join([]string{line1, line2, line3}, "\n")
}

func (m model) currentFile(w int) string {
	current := m.currentPath
	if current == "" {
		current = "waiting for first file..."
	}
	pct := progress(m.currentBytes, m.currentTotal)
	barWidth := max(w-38, 10)
	line1 := fit(titleSt.Render("CURRENT FILE"), w)
	line2 := textSt.Render(truncate(current, w))
	line3 := joinColumns(w,
		bar(barWidth, pct, titleSt)+"  "+titleSt.Render(fmt.Sprintf("%d%%", int(math.Round(pct*100)))),
		formatBytes(m.currentBytes)+" / "+formatBytes(m.currentTotal),
		formatBytesPerSecond(m.currentSpeed),
	)
	return strings.Join([]string{line1, line2, line3}, "\n")
}

func (m model) bottomPanels(w, panelHeight int) string {
	gap := 2
	leftW := int(float64(w) * 0.64)
	rightW := w - leftW - gap
	if rightW < 30 {
		rightW = 30
		leftW = w - rightW - gap
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, m.activityPanel(leftW, panelHeight), strings.Repeat(" ", gap), m.statsPanel(rightW, panelHeight))
}

func (m model) activityPanel(w, height int) string {
	bodyW := max(w-4, 10)
	maxLines := max(height-4, 1)
	start := max(len(m.logs)-maxLines, 0)
	rows := make([]string, 0, maxLines)
	for _, line := range m.logs[start:] {
		prefix := mutedSt.Render("["+line.at.Format("15:04:05")+"]") + " " + line.style.Render(line.mark) + "  "
		rows = append(rows, fit(prefix+line.style.Render(truncate(line.text, max(bodyW-16, 1))), bodyW))
	}
	for len(rows) < maxLines {
		rows = append(rows, "")
	}
	return box("TRANSFER ACTIVITY (live)", w, height, strings.Join(rows, "\n"))
}

func (m model) statsPanel(w, height int) string {
	speed := m.avgSpeed()
	remaining := uint64(0)
	if m.totalBytes > m.doneBytes {
		remaining = m.totalBytes - m.doneBytes
	}
	lines := []string{
		fmt.Sprintf("Directories:      %6d", m.directories),
		fmt.Sprintf("Files Found:      %6d", m.filesFound),
		fmt.Sprintf("Total Size:   %10s", formatBytes(m.totalBytes)),
		"",
		fmt.Sprintf("Downloaded:   %10s", formatBytes(m.doneBytes)),
		fmt.Sprintf("Remaining:    %10s", formatBytes(remaining)),
		"",
		fmt.Sprintf("Avg Speed:    %10s", formatBytesPerSecond(speed)),
		fmt.Sprintf("Elapsed:      %10s", formatDuration(m.now.Sub(m.start))),
		fmt.Sprintf("ETA:          %10s", etaString(m.totalBytes, m.doneBytes, speed)),
	}
	maxLines := max(height-4, 1)
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	bodyW := max(w-4, 10)
	for i, line := range lines {
		lines[i] = truncate(line, bodyW)
	}
	for len(lines) < maxLines {
		lines = append(lines, "")
	}
	return box("STATS", w, height, textSt.Render(strings.Join(lines, "\n")))
}

func (m model) footer(w int) string {
	items := []string{
		titleSt.Render("[P]") + " Pause",
		titleSt.Render("[R]") + " Retry Failed",
		titleSt.Render("[L]") + " Log",
		titleSt.Render("[O]") + " Options",
		titleSt.Render("[Q]") + " Quit",
	}
	return spaced(items, "     ", w)
}

func (m *model) addLog(mark, text string, style lipgloss.Style) {
	m.logs = append(m.logs, activityLine{at: time.Now(), mark: mark, text: text, style: style})
	if len(m.logs) > 200 {
		m.logs = m.logs[len(m.logs)-200:]
	}
}

func (m model) avgSpeed() float64 {
	elapsed := m.now.Sub(m.start).Seconds()
	if elapsed <= 0 {
		return 0
	}
	return float64(m.doneBytes) / elapsed
}

func waitEvent(events <-chan downloader.Event) tea.Cmd {
	return func() tea.Msg {
		event, ok := <-events
		if !ok {
			return eventsClosedMsg{}
		}
		return eventMsg(event)
	}
}

func waitResult(results <-chan Result) tea.Cmd {
	return func() tea.Msg {
		return resultMsg(<-results)
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func sep(w int) string {
	return lipgloss.NewStyle().Foreground(border).Render(strings.Repeat("─", w))
}

func box(title string, width, height int, body string) string {
	return lipgloss.NewStyle().
		Width(width-2).
		Height(height).
		Border(lipgloss.NormalBorder()).
		BorderForeground(border).
		Padding(1, 1).
		Render(titleSt.Render(title) + "\n" + body)
}

func bar(width int, ratio float64, filled lipgloss.Style) string {
	width = max(width, 1)
	filledCells := int(math.Round(float64(width) * clampFloat(ratio, 0, 1)))
	if filledCells > width {
		filledCells = width
	}
	return filled.Render(strings.Repeat("█", filledCells)) + mutedSt.Render(strings.Repeat("█", width-filledCells))
}

func joinColumns(width int, cols ...string) string {
	if len(cols) == 0 {
		return ""
	}
	plainLens := make([]int, len(cols))
	total := 0
	for i, col := range cols {
		plainLens[i] = lipgloss.Width(col)
		total += plainLens[i]
	}
	if len(cols) == 1 || total >= width {
		return fit(strings.Join(cols, "  "), width)
	}
	gap := (width - total) / (len(cols) - 1)
	if gap < 1 {
		gap = 1
	}
	return fit(strings.Join(cols, strings.Repeat(" ", gap)), width)
}

func spaced(parts []string, sep string, width int) string {
	return fit(strings.Join(parts, sep), width)
}

func progress(done, total uint64) float64 {
	if total == 0 {
		return 0
	}
	return clampFloat(float64(done)/float64(total), 0, 1)
}

func percent(done, total uint64) int {
	if total == 0 {
		return 0
	}
	return int(math.Round(progress(done, total) * 100))
}

func formatBytes(v uint64) string {
	const unit = 1024
	if v < unit {
		return fmt.Sprintf("%d B", v)
	}
	div, exp := uint64(unit), 0
	for n := v / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(v)/float64(div), "KMGTPE"[exp])
}

func formatBytesPerSecond(v float64) string {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return "0 B/s"
	}
	return formatBytes(uint64(v)) + "/s"
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Round(time.Second).Seconds())
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

func etaString(total, done uint64, speed float64) string {
	if speed <= 0 || total == 0 || done >= total {
		return "00:00:00"
	}
	return formatDuration(time.Duration(float64(total-done)/speed) * time.Second)
}

func statusStyle(status string) lipgloss.Style {
	switch strings.ToLower(status) {
	case "failed", "cancelling":
		return badSt
	case "complete", "connected", "downloading":
		return okSt
	default:
		return titleSt
	}
}

func truncate(s string, width int) string {
	if width <= 1 {
		return ""
	}
	return ansi.Truncate(s, width, "...")
}

func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(s, width, "")
}

func nonEmpty(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func clamp(v, low, high int) int {
	return max(low, min(v, high))
}

func clampFloat(v, low, high float64) float64 {
	return math.Max(low, math.Min(v, high))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
