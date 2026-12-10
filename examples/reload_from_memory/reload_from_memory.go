// Example reload_from_memory shows how to keep the WURFL data up to date without curl and without
// writing to the filesystem, as needed in minimal or read-only containers.
//
// The engine is created from a wurfl.zip on disk; then the WURFL Snapshot is downloaded with
// net/http into a memory buffer and loaded with ReloadRootFromMemory. The file on disk is never
// modified: if the process restarts, it loads the on-disk file again until a new download succeeds.
//
// # How to run
//
// Requirements: the WURFL InFuze C API installed, a wurfl.zip on disk and your WURFL Snapshot URL.
// The Snapshot URL is never hardcoded: pass it with -url or with the SM_UPDATER_DATA_URL variable.
// Its file extension (.zip, .gz or .xml) selects the data format.
//
// Flags:
//
//	-wurfl     WURFL file loaded at startup (default /usr/share/wurfl/wurfl.zip)
//	-url       WURFL Snapshot URL (default $SM_UPDATER_DATA_URL)
//	-interval  how often to check for updates, e.g. 24h; 0 (default) updates once and exits
//
// From the module root, update once and exit:
//
//	export SM_UPDATER_DATA_URL=<your WURFL Snapshot URL>
//	go run ./examples/reload_from_memory
//
// Keep running and check for updates every 24 hours, until Ctrl-C or SIGTERM:
//
//	go run ./examples/reload_from_memory -wurfl ./wurfl.zip -interval 24h
//
// Or build a binary, e.g. for a container image:
//
//	go build -o reload_from_memory ./examples/reload_from_memory
//	./reload_from_memory -url "$SM_UPDATER_DATA_URL" -interval 24h
//
// Library logs are written to stderr.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	wurfl "github.com/WURFL/golang-wurfl"
)

// maxDownloadSize caps the downloaded body, so a wrong URL cannot exhaust memory. The full WURFL XML is ~60 MB.
const maxDownloadSize = 256 << 20

// testUA is the User-Agent looked up before and after every reload, to show the engine keeps working.
const testUA = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"

// downloader fetches the WURFL Snapshot over HTTP, remembering the validators of the last
// successful download so that later requests are conditional (HTTP 304 when nothing changed).
type downloader struct {
	client       *http.Client
	url          string
	etag         string // ETag of the last downloaded file, sent back as If-None-Match
	lastModified string // Last-Modified of the last downloaded file, sent back as If-Modified-Since
}

// fetch downloads the file into memory. It returns nil data and nil error when the server
// answers 304 Not Modified, meaning the loaded data is already the latest one.
func (d *downloader) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url, nil)
	if err != nil {
		return nil, err
	}
	if d.etag != "" {
		req.Header.Set("If-None-Match", d.etag)
	}
	if d.lastModified != "" {
		req.Header.Set("If-Modified-Since", d.lastModified)
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	// Read one byte more than the cap: if it arrives, the body is too large.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownloadSize {
		return nil, fmt.Errorf("download larger than %d bytes", maxDownloadSize)
	}

	// Store the validators only after a complete download, so a failed one is retried in full.
	d.etag = resp.Header.Get("ETag")
	d.lastModified = resp.Header.Get("Last-Modified")
	return data, nil
}

// formatFromURL picks the ReloadRootFromMemory data format from the file extension in the URL path.
func formatFromURL(rawURL string) (int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, err
	}
	p := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(p, ".zip"):
		return wurfl.WurflUpdaterDataFormatZip, nil
	case strings.HasSuffix(p, ".gz"):
		return wurfl.WurflUpdaterDataFormatGz, nil
	case strings.HasSuffix(p, ".xml"):
		return wurfl.WurflUpdaterDataFormatPlain, nil
	}
	return 0, fmt.Errorf("cannot infer data format from URL path %q (expected .zip, .gz or .xml)", u.Path)
}

// printState prints which data the engine is using and the result of a sample lookup.
func printState(engine *wurfl.Wurfl, label string) {
	fmt.Printf("[%s]\n  info:         %s\n  last updated: %s\n  last load:    %s\n",
		label, engine.GetInfo(), engine.GetLastUpdated(), engine.GetLastLoadTime())

	device, err := engine.LookupUserAgent(testUA)
	if err != nil {
		fmt.Printf("  lookup error: %v\n", err)
		return
	}
	defer device.Destroy()
	id, _ := device.GetDeviceID()
	model, _ := device.GetStaticCap("model_name")
	fmt.Printf("  lookup:       %s (model_name=%s)\n", id, model)
}

// update downloads the Snapshot and, if it changed, loads it into the running engine.
// On any error the engine keeps serving the data it already has.
func update(ctx context.Context, engine *wurfl.Wurfl, d *downloader, format int) {
	data, err := d.fetch(ctx)
	if err != nil {
		fmt.Printf("download failed, keeping current data: %v\n", err)
		return
	}
	if data == nil {
		fmt.Println("WURFL data not modified since last download")
		return
	}
	fmt.Printf("downloaded %d bytes, reloading from memory ...\n", len(data))

	// Reloads must not run concurrently: here they are sequential by construction.
	if err := engine.ReloadRootFromMemory(data, format); err != nil {
		fmt.Printf("reload failed, keeping current data: %v\n", err)
		return
	}
	printState(engine, "after reload")
}

func main() {
	wurflPath := flag.String("wurfl", "/usr/share/wurfl/wurfl.zip", "WURFL file loaded at startup")
	dataURL := flag.String("url", os.Getenv("SM_UPDATER_DATA_URL"), "WURFL Snapshot URL (default: $SM_UPDATER_DATA_URL)")
	interval := flag.Duration("interval", 0, "check for updates periodically (e.g. 24h); 0 updates once and exits")
	flag.Parse()

	if *dataURL == "" {
		fmt.Println("missing Snapshot URL: use -url or set SM_UPDATER_DATA_URL")
		os.Exit(2)
	}
	format, err := formatFromURL(*dataURL)
	if err != nil {
		fmt.Println(err)
		os.Exit(2)
	}

	// Patches, if any, must be loaded with WithPatchesReloadableFromMemory(), otherwise
	// ReloadRootFromMemory fails with ErrInputOutputFailure.
	engine, err := wurfl.Create(*wurflPath, nil, nil, -1, wurfl.WurflCacheProviderLru, "100000")
	if err != nil {
		fmt.Printf("error creating WURFL engine: %v\n", err)
		os.Exit(1)
	}
	defer engine.Destroy()

	// "-" sends libwurfl log messages to stderr, convenient in containers.
	if err := engine.SetLogPath("-"); err != nil {
		fmt.Printf("cannot set log path: %v\n", err)
	}
	printState(engine, "loaded from "+*wurflPath)

	// Stop on Ctrl-C or SIGTERM (container shutdown), aborting an in-flight download.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The client timeout bounds the whole request, body download included.
	d := &downloader{client: &http.Client{Timeout: 5 * time.Minute}, url: *dataURL}

	update(ctx, engine, d, format)
	if *interval <= 0 {
		return
	}

	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			fmt.Println("stopping")
			return
		case <-ticker.C:
			update(ctx, engine, d, format)
		}
	}
}
