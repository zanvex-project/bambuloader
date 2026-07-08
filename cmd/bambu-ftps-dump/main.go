package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	"github.com/jlaffaye/ftp"

	"bambuloader/internal/downloader"
	"bambuloader/internal/tui"
)

const (
	exitOK       = 0
	exitFatal    = 1
	exitUsage    = 2
	exitPartial  = 3
	defaultPort  = 990
	defaultOut   = "./download"
	defaultTO    = 30 * time.Second
	version      = "v1.0.0"
	programUsage = `Usage:
  bambu-ftps-dump --user USERNAME --pw PASSWORD --ip 1.2.3.4 [options]

Options:
  --out PATH                Zielordner (default ./download)
  --port PORT               FTPS implicit TLS Port (default 990)
  --insecure-skip-verify    TLS-Zertifikat/SNI-Pruefung deaktivieren
  --timeout DURATION        Verbindungs-/Operationstimeout (default 30s)
  --notui                   Ohne Terminal-UI laufen und nur Logs/Summary ausgeben
`
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	var (
		user               string
		password           string
		ip                 string
		out                string
		port               int
		insecureSkipVerify bool
		noTUI              bool
		timeout            time.Duration
	)

	fs := flag.NewFlagSet("bambu-ftps-dump", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&user, "user", "", "FTP username")
	// --pw is supported because the requested CLI requires it. An env var or
	// interactive prompt would be safer because process arguments can be visible
	// to other local users.
	fs.StringVar(&password, "pw", "", "FTP password/access code")
	fs.StringVar(&ip, "ip", "", "Printer IP address")
	fs.StringVar(&out, "out", defaultOut, "Output directory")
	fs.IntVar(&port, "port", defaultPort, "FTPS implicit TLS port")
	fs.BoolVar(&insecureSkipVerify, "insecure-skip-verify", false, "Skip TLS certificate verification")
	fs.BoolVar(&noTUI, "notui", false, "Disable terminal UI")
	fs.DurationVar(&timeout, "timeout", defaultTO, "Connection and operation timeout")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), programUsage)
	}

	if err := fs.Parse(args); err != nil {
		fs.Usage()
		return exitUsage
	}
	if user == "" || password == "" || ip == "" {
		fs.Usage()
		return exitUsage
	}
	if port <= 0 || port > 65535 {
		log.Printf("invalid --port: %d", port)
		return exitUsage
	}

	addr := net.JoinHostPort(ip, fmt.Sprintf("%d", port))
	tlsConfig := &tls.Config{
		ServerName:         ip,
		InsecureSkipVerify: insecureSkipVerify, //nolint:gosec // explicitly controlled by CLI flag for printer cert/SNI mismatches
		MinVersion:         tls.VersionTLS12,
	}

	conn, err := ftp.Dial(
		addr,
		ftp.DialWithTLS(tlsConfig),
		ftp.DialWithTimeout(timeout),
	)
	if err != nil {
		log.Printf("FTPS connection failed: %v", err)
		return exitFatal
	}
	defer func() {
		if err := conn.Quit(); err != nil {
			log.Printf("FTPS quit failed: %v", err)
		}
	}()

	if err := conn.Login(user, password); err != nil {
		log.Printf("FTPS login failed for user %q: %v", user, err)
		return exitFatal
	}

	var summary downloader.Summary
	if noTUI {
		summary, err = downloader.Dump(downloader.FTPServerConn{Conn: conn}, out, log.Default())
	} else {
		summary, err = tui.Run(context.Background(), tui.Config{
			Version:  version,
			Addr:     addr,
			User:     user,
			Protocol: "FTPS (Implicit TLS)",
		}, func(ctx context.Context, events chan<- downloader.Event) (downloader.Summary, error) {
			return downloader.DumpWithOptions(
				ctx,
				downloader.FTPServerConn{Conn: conn},
				out,
				log.New(io.Discard, "", 0),
				downloader.Options{Events: events},
			)
		})
	}
	if err != nil {
		log.Printf("dump failed: %v", err)
		printSummary(summary)
		return exitFatal
	}

	printSummary(summary)
	if summary.Failed > 0 {
		return exitPartial
	}
	return exitOK
}

func printSummary(summary downloader.Summary) {
	fmt.Printf("Summary:\n")
	fmt.Printf("  Dateien gefunden: %d\n", summary.FilesFound)
	fmt.Printf("  Heruntergeladen:   %d\n", summary.Downloaded)
	fmt.Printf("  Uebersprungen:     %d\n", summary.Skipped)
	fmt.Printf("  Fehlgeschlagen:    %d\n", summary.Failed)
	fmt.Printf("  Zielordner:        %s\n", summary.OutDir)
}
