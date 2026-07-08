package downloader

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jlaffaye/ftp"
)

type FTPClient interface {
	List(remotePath string) ([]*ftp.Entry, error)
	Retr(remotePath string) (io.ReadCloser, error)
}

type FTPServerConn struct {
	Conn *ftp.ServerConn
}

func (c FTPServerConn) List(remotePath string) ([]*ftp.Entry, error) {
	return c.Conn.List(remotePath)
}

func (c FTPServerConn) Retr(remotePath string) (io.ReadCloser, error) {
	return c.Conn.Retr(remotePath)
}

type Summary struct {
	FilesFound  int
	Downloaded  int
	Skipped     int
	Failed      int
	OutDir      string
	Directories int
	TotalBytes  uint64
	DoneBytes   uint64
}

func Dump(client FTPClient, outDir string, logger *log.Logger) (Summary, error) {
	return DumpWithOptions(context.Background(), client, outDir, logger, Options{})
}

type EventKind string

const (
	EventStatus       EventKind = "status"
	EventListStart    EventKind = "list_start"
	EventScanDone     EventKind = "scan_done"
	EventFileStart    EventKind = "file_start"
	EventFileProgress EventKind = "file_progress"
	EventFileDone     EventKind = "file_done"
	EventFileSkipped  EventKind = "file_skipped"
	EventFileFailed   EventKind = "file_failed"
	EventDone         EventKind = "done"
)

type Event struct {
	Kind            EventKind
	Time            time.Time
	Message         string
	Path            string
	Error           error
	FilesFound      int
	Directories     int
	Downloaded      int
	Skipped         int
	Failed          int
	TotalBytes      uint64
	DoneBytes       uint64
	CurrentBytes    uint64
	CurrentTotal    uint64
	CurrentFileSize uint64
}

type Options struct {
	Events chan<- Event
}

type remoteFile struct {
	Path string
	Size uint64
}

func DumpWithOptions(ctx context.Context, client FTPClient, outDir string, logger *log.Logger, opts Options) (Summary, error) {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return Summary{OutDir: outDir}, fmt.Errorf("resolve output directory: %w", err)
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return Summary{OutDir: absOut}, fmt.Errorf("create output directory: %w", err)
	}

	summary := Summary{OutDir: absOut}
	emit(opts.Events, snapshot(EventStatus, summary, "Connected", ""))

	var files []remoteFile
	if err := scan(ctx, client, "/", absOut, logger, &summary, &files, opts.Events, true); err != nil {
		return summary, err
	}
	emit(opts.Events, snapshot(EventScanDone, summary, "Scan complete", ""))

	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		skipped, bytesDone, err := downloadFile(ctx, client, file.Path, absOut, file.Size, summary.DoneBytes, summary.TotalBytes, opts.Events)
		if err != nil {
			logger.Printf("download failed for %q: %v", file.Path, err)
			summary.Failed++
			emit(opts.Events, snapshot(EventFileFailed, summary, err.Error(), file.Path))
			continue
		}
		summary.DoneBytes += bytesDone
		if skipped {
			summary.Skipped++
			emit(opts.Events, snapshot(EventFileSkipped, summary, "Skipped same size", file.Path))
		} else {
			summary.Downloaded++
			emit(opts.Events, snapshot(EventFileDone, summary, "Downloaded", file.Path))
		}
	}

	emit(opts.Events, snapshot(EventDone, summary, "Done", ""))
	return summary, nil
}

func scan(ctx context.Context, client FTPClient, remoteDir, absOut string, logger *log.Logger, summary *Summary, files *[]remoteFile, events chan<- Event, root bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	emit(events, snapshot(EventListStart, *summary, "Listing "+remoteDir, remoteDir))

	entries, err := client.List(remoteDir)
	if err != nil {
		if root {
			return fmt.Errorf("list FTP root: %w", err)
		}
		logger.Printf("list failed for %q: %v", remoteDir, err)
		summary.Failed++
		return nil
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry == nil || entry.Name == "." || entry.Name == ".." {
			continue
		}

		remotePath, err := cleanRemoteChild(remoteDir, entry.Name)
		if err != nil {
			logger.Printf("invalid remote path in %q/%q: %v", remoteDir, entry.Name, err)
			summary.Failed++
			continue
		}

		switch entry.Type {
		case ftp.EntryTypeFolder:
			summary.Directories++
			localDir, err := localPath(absOut, remotePath)
			if err != nil {
				logger.Printf("unsafe local directory for %q: %v", remotePath, err)
				summary.Failed++
				emit(events, snapshot(EventFileFailed, *summary, err.Error(), remotePath))
				continue
			}
			if err := os.MkdirAll(localDir, 0o755); err != nil {
				logger.Printf("create directory failed for %q: %v", localDir, err)
				summary.Failed++
				emit(events, snapshot(EventFileFailed, *summary, err.Error(), remotePath))
				continue
			}
			if err := scan(ctx, client, remotePath, absOut, logger, summary, files, events, false); err != nil {
				return err
			}
		case ftp.EntryTypeFile:
			*files = append(*files, remoteFile{Path: remotePath, Size: entry.Size})
			summary.FilesFound++
			summary.TotalBytes += entry.Size
		default:
			logger.Printf("skipping unsupported FTP entry %q with type %v", remotePath, entry.Type)
		}
	}

	return nil
}

func downloadFile(ctx context.Context, client FTPClient, remotePath, absOut string, remoteSize, doneBefore, totalBytes uint64, events chan<- Event) (bool, uint64, error) {
	localFile, err := localPath(absOut, remotePath)
	if err != nil {
		return false, 0, err
	}

	emit(events, Event{
		Kind:         EventFileStart,
		Time:         time.Now(),
		Path:         remotePath,
		TotalBytes:   totalBytes,
		DoneBytes:    doneBefore,
		CurrentTotal: remoteSize,
	})

	if sameSize(localFile, remoteSize) {
		return true, remoteSize, nil
	}

	if err := os.MkdirAll(filepath.Dir(localFile), 0o755); err != nil {
		return false, 0, fmt.Errorf("create parent directory: %w", err)
	}

	reader, err := client.Retr(remotePath)
	if err != nil {
		return false, 0, fmt.Errorf("retrieve remote file: %w", err)
	}

	tmpFile := localFile + ".part"
	out, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		_ = reader.Close()
		return false, 0, fmt.Errorf("create local file: %w", err)
	}

	progress := &progressReader{
		ctx:        ctx,
		reader:     reader,
		remotePath: remotePath,
		total:      remoteSize,
		doneBefore: doneBefore,
		totalBytes: totalBytes,
		events:     events,
	}
	bytesWritten, copyErr := io.Copy(out, progress)
	readerCloseErr := reader.Close()
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpFile)
		return false, uint64(maxInt64(bytesWritten, 0)), fmt.Errorf("write local file: %w", copyErr)
	}
	if readerCloseErr != nil {
		_ = os.Remove(tmpFile)
		return false, uint64(maxInt64(bytesWritten, 0)), fmt.Errorf("finish remote transfer: %w", readerCloseErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpFile)
		return false, uint64(maxInt64(bytesWritten, 0)), fmt.Errorf("close local file: %w", closeErr)
	}

	if err := os.Rename(tmpFile, localFile); err != nil {
		_ = os.Remove(tmpFile)
		return false, uint64(maxInt64(bytesWritten, 0)), fmt.Errorf("move completed file into place: %w", err)
	}
	return false, uint64(maxInt64(bytesWritten, 0)), nil
}

type progressReader struct {
	ctx        context.Context
	reader     io.Reader
	remotePath string
	total      uint64
	current    uint64
	doneBefore uint64
	totalBytes uint64
	events     chan<- Event
	lastEmit   time.Time
}

func (r *progressReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if n > 0 {
		r.current += uint64(n)
		now := time.Now()
		if now.Sub(r.lastEmit) >= 100*time.Millisecond || r.current == r.total {
			r.lastEmit = now
			emit(r.events, Event{
				Kind:         EventFileProgress,
				Time:         now,
				Path:         r.remotePath,
				TotalBytes:   r.totalBytes,
				DoneBytes:    r.doneBefore + r.current,
				CurrentBytes: r.current,
				CurrentTotal: r.total,
			})
		}
	}
	return n, err
}

func sameSize(localFile string, remoteSize uint64) bool {
	info, err := os.Stat(localFile)
	if err != nil || info.IsDir() || info.Size() < 0 {
		return false
	}
	return uint64(info.Size()) == remoteSize
}

func cleanRemoteChild(remoteDir, name string) (string, error) {
	if name == "" || path.IsAbs(name) || strings.Contains(name, "\\") {
		return "", fmt.Errorf("entry name must be a relative FTP path segment")
	}
	if strings.Contains(name, "/") {
		return "", fmt.Errorf("entry name must not contain path separators")
	}

	cleanDir := path.Clean("/" + strings.TrimPrefix(remoteDir, "/"))
	if cleanDir == "." {
		cleanDir = "/"
	}
	cleaned := path.Clean(path.Join(cleanDir, name))
	if cleaned == "." || !path.IsAbs(cleaned) {
		return "", fmt.Errorf("remote path escaped root")
	}
	for _, part := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		if part == ".." {
			return "", fmt.Errorf("remote path contains traversal")
		}
	}
	return cleaned, nil
}

func localPath(absOut, remotePath string) (string, error) {
	cleaned := path.Clean("/" + strings.TrimPrefix(remotePath, "/"))
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" {
		return absOut, nil
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "\\") {
			return "", fmt.Errorf("unsafe remote path %q", remotePath)
		}
	}

	target := filepath.Join(absOut, filepath.FromSlash(rel))
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve local target: %w", err)
	}

	if absTarget != absOut && !strings.HasPrefix(absTarget, absOut+string(os.PathSeparator)) {
		return "", fmt.Errorf("local target escapes output directory")
	}
	return absTarget, nil
}

func emit(events chan<- Event, event Event) {
	if events == nil {
		return
	}
	if event.Time.IsZero() {
		event.Time = time.Now()
	}
	select {
	case events <- event:
	default:
	}
}

func snapshot(kind EventKind, summary Summary, message, remotePath string) Event {
	return Event{
		Kind:        kind,
		Time:        time.Now(),
		Message:     message,
		Path:        remotePath,
		FilesFound:  summary.FilesFound,
		Directories: summary.Directories,
		Downloaded:  summary.Downloaded,
		Skipped:     summary.Skipped,
		Failed:      summary.Failed,
		TotalBytes:  summary.TotalBytes,
		DoneBytes:   summary.DoneBytes,
	}
}

func maxInt64(v, minimum int64) int64 {
	if v < minimum {
		return minimum
	}
	return v
}
