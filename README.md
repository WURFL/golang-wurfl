# Overview
golang-wurfl is a Go language binding to the WURFL InFuze C API. For this module to work you need to have the WURFL InFuze C API installed (https://www.scientiamobile.com/secondary-products/wurfl-infuze-for-c/)

# Getting Started
```
go get -u github.com/WURFL/golang-wurfl
```

# Usage
``` go
package main

import (
	"fmt"
	"os"

	wurfl "github.com/WURFL/golang-wurfl"
)

func main() {

	// Replace this with your own WURFL updater URL
	wurflUpdaterURL := "https://data.scientiamobile.com/xxxxx/wurfl.zip"

	fmt.Println("Downloading WURFL file ...")

	err := wurfl.Download(wurflUpdaterURL, ".")

	if err != nil {
		fmt.Printf("Error downloading WURFL file: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("WURFL file downloaded successfully")

	wengine, err := wurfl.Create("./wurfl.zip", nil, nil, -1, wurfl.WurflCacheProviderLru, "100000")

	if err != nil {
		fmt.Printf("Error creating WURFL engine: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Engine loaded, version : ", wengine.GetAPIVersion(), "wurfl info ", wengine.GetInfo())

	c := wengine.GetAllCaps()
	fmt.Println("Capabilities available = ", c)

	ua := "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36"

	device, err := wengine.LookupUserAgent(ua)
	if err != nil {
		fmt.Printf("Error in lookup: %v", err)
		os.Exit(1)
	}

	deviceid, err := device.GetDeviceID()
	if err != nil {
		fmt.Printf("Error in GetDeviceID: %v", err)
		os.Exit(1)
	}
	fmt.Println(deviceid)

	cap, _ := device.GetStaticCap("model_name")
	fmt.Printf("model_name = %s\n", cap)

	vcap, _ := device.GetVirtualCap("is_android")
	fmt.Printf("is_android = %s\n", vcap)

	if wengine.IsUserAgentFrozen(ua) {
		fmt.Printf("UA %s is frozen. Sec-Ch-Ua headers are necessary for correct device identification.\n", ua)
	}

	device.Destroy()
	wengine.Destroy()
}

```
# Reloading WURFL data at runtime

The engine can switch to new WURFL data without being recreated. Lookups keep working during the reload, and if the reload fails the engine keeps serving the data it already has.

- `ReloadRoot(newRoot string) error` loads a new data file, which must have the same extension as the file passed to `Create`, and replaces the original file with it. An empty `newRoot` reloads the original file, e.g. after another process has replaced it on disk.
- `ReloadRootFromMemory(data []byte, format int) error` loads WURFL data from a memory buffer, with no file I/O: useful in containers without curl or with a read-only filesystem. `format` is one of `WurflUpdaterDataFormatZip`, `WurflUpdaterDataFormatGz` or `WurflUpdaterDataFormatPlain`. The file on disk is not modified, so a restarted process loads it again. After a memory reload `GetInfo()` reports `LOAD_FROM_MEMORY` in place of the file path.

``` go
// data holds the WURFL Snapshot, e.g. downloaded with net/http
if err := wengine.ReloadRootFromMemory(data, wurfl.WurflUpdaterDataFormatZip); err != nil {
	fmt.Printf("reload failed, keeping current data: %v\n", err)
}
```

Patches are re-read from disk on every `ReloadRoot`, and they make `ReloadRootFromMemory` fail with `ErrInputOutputFailure`. To use patches with memory reloads, pass the `WithPatchesReloadableFromMemory()` option to `Create`: patch files are then read once and reapplied by every reload, while later edits to them are ignored until a new `Create`.

``` go
wengine, err := wurfl.Create("./wurfl.zip", []string{"./patch.xml"}, nil, -1,
	wurfl.WurflCacheProviderLru, "100000", wurfl.WithPatchesReloadableFromMemory())
```

Reloads must not run concurrently: call them from a single goroutine and do not mix them with the updater started by `UpdaterStart()`.

To see what happens during a reload, `SetLogPath("-")` and `SetUpdaterLogPath("-")` send the library logs to stderr. Reload messages go to the updater log.

See [examples/reload_from_memory](examples/reload_from_memory/reload_from_memory.go) for a complete program that downloads the WURFL Snapshot with net/http, from the URL in `SM_UPDATER_DATA_URL`, and reloads it from memory.
