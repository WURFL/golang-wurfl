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
	"errors"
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

// testUA is the User-Agent looked up before and after every reload, to show the engine keeps working.
const testUA = "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"

// fetch downloads the WURFL Snapshot at dataURL into memory.
// Errors never include the URL, whose path carries the license key. For simplicity every call downloads
// the whole file: conditional requests (ETag / If-Modified-Since) are omitted.
func fetch(ctx context.Context, client *http.Client, dataURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dataURL, nil)
	if err != nil {
		return nil, errors.New("invalid Snapshot URL")
	}

	resp, err := client.Do(req)
	if err != nil {
		// *url.Error embeds the full URL: keep only the underlying cause
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, uerr.Err
		}
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	return io.ReadAll(resp.Body)
}

// formatFromURL picks the ReloadRootFromMemory data format from the file extension in the URL path.
func formatFromURL(rawURL string) (int, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, errors.New("invalid Snapshot URL")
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
	// the path is not printed: it contains the license key
	return 0, errors.New("cannot infer data format from the Snapshot URL (expected .zip, .gz or .xml)")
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

// update downloads the Snapshot and loads it into the running engine.
// On any error the engine keeps serving the data it already has.
func update(ctx context.Context, engine *wurfl.Wurfl, client *http.Client, dataURL string, format int) {
	data, err := fetch(ctx, client, dataURL)
	if err != nil {
		fmt.Printf("download failed, keeping current data: %v\n", err)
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

	// No patches: with patches ReloadRootFromMemory fails with ErrInputOutputFailure.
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
	client := &http.Client{Timeout: 5 * time.Minute}

	update(ctx, engine, client, *dataURL, format)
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
			update(ctx, engine, client, *dataURL, format)
		}
	}
}
