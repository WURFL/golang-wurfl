// WURFL InFuze Golang module
//
// Tests for ReloadRoot, ReloadRootFromMemory and the WithPatchesReloadableFromMemory Create option.

package wurfl_test

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wurfl "github.com/WURFL/golang-wurfl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Wurfl type must keep satisfying the Updater interface, which now includes the reload methods.
var _ wurfl.Updater = (*wurfl.Wurfl)(nil)

const (
	// reloadTestUA is a common smartphone User-Agent used to check that the engine still answers lookups.
	reloadTestUA = "Mozilla/5.0 (iPhone; CPU iPhone OS 12_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/12.0 Mobile/15E148 Safari/604.1"
	// patchTestDeviceID is the id of the device that the test patch adds to the engine.
	patchTestDeviceID = "golang_reload_test_patch_device"
)

// reloadTestData caches the installed wurfl.zip and its extracted XML, shared by every reload test.
var reloadTestData struct {
	once sync.Once
	root string // path of the installed wurfl.zip
	zip  []byte // raw content of wurfl.zip
	xml  []byte // wurfl.xml extracted from wurfl.zip
	err  error
}

// loadReloadTestData returns the installed wurfl.zip path, its bytes and the XML inside it; skips if not installed.
func loadReloadTestData(t *testing.T) (root string, zipData []byte, xmlData []byte) {
	t.Helper()
	reloadTestData.once.Do(func() {
		for _, candidate := range []string{"/usr/local/share/wurfl/wurfl.zip", "/usr/share/wurfl/wurfl.zip"} {
			if _, err := os.Stat(candidate); err == nil {
				reloadTestData.root = candidate
				break
			}
		}
		if reloadTestData.root == "" {
			return
		}
		reloadTestData.zip, reloadTestData.err = os.ReadFile(reloadTestData.root)
		if reloadTestData.err != nil {
			return
		}
		reloadTestData.xml, reloadTestData.err = extractXMLFromZip(reloadTestData.zip)
	})
	if reloadTestData.root == "" {
		t.Skip("wurfl.zip not installed")
	}
	require.NoError(t, reloadTestData.err)
	return reloadTestData.root, reloadTestData.zip, reloadTestData.xml
}

// extractXMLFromZip returns the content of the first .xml entry of a zip archive.
func extractXMLFromZip(data []byte) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, ".xml") {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, errors.New("no xml file found in zip")
}

// markedXML returns a copy of the WURFL XML whose <ver> starts with marker, so GetInfo shows which data is loaded.
func markedXML(t *testing.T, marker string) []byte {
	t.Helper()
	_, _, xmlData := loadReloadTestData(t)
	marked := bytes.Replace(xmlData, []byte("<ver>"), []byte("<ver>"+marker+" "), 1)
	require.NotEqual(t, len(xmlData), len(marked), "<ver> element not found in wurfl.xml")
	return marked
}

// zipOf packs xmlData as wurfl.xml into an in-memory zip archive.
func zipOf(t *testing.T, xmlData []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("wurfl.xml")
	require.NoError(t, err)
	_, err = w.Write(xmlData)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// gzOf compresses xmlData with gzip in memory.
func gzOf(t *testing.T, xmlData []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(xmlData)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

// tempRoot copies the installed wurfl.zip into a fresh temp dir, so file reloads never touch the installed file.
func tempRoot(t *testing.T) string {
	t.Helper()
	root, _, _ := loadReloadTestData(t)
	dst := filepath.Join(t.TempDir(), "wurfl.zip")
	require.NoError(t, copyFile(root, dst))
	return dst
}

// newReloadEngine creates an engine on root with the given patches and options, destroyed when the test ends.
func newReloadEngine(t *testing.T, root string, patches []string, opts ...wurfl.CreateOption) *wurfl.Wurfl {
	t.Helper()
	w, err := wurfl.Create(root, patches, nil, -1, wurfl.WurflCacheProviderLru, "10000", opts...)
	require.NoError(t, err)
	t.Cleanup(w.Destroy)
	return w
}

// writeTestPatch writes a patch adding patchTestDeviceID with the given brand_name.
func writeTestPatch(t *testing.T, path string, brand string) {
	t.Helper()
	patch := `<wurfl_patch><devices>` +
		`<device id="` + patchTestDeviceID + `" user_agent="GolangReloadTestPatch/1.0" fall_back="generic">` +
		`<group id="product_info"><capability name="brand_name" value="` + brand + `"/></group>` +
		`</device></devices></wurfl_patch>`
	require.NoError(t, os.WriteFile(path, []byte(patch), 0o644))
}

// patchedBrand returns the brand_name of the patched test device as currently seen by the engine.
func patchedBrand(t *testing.T, w *wurfl.Wurfl) string {
	t.Helper()
	d, err := w.LookupDeviceID(patchTestDeviceID)
	require.NoError(t, err)
	defer d.Destroy()
	return d.GetCapability("brand_name")
}

// lookupDeviceID returns the wurfl id matched for reloadTestUA, failing the test if the engine cannot answer.
func lookupDeviceID(t *testing.T, w *wurfl.Wurfl) string {
	t.Helper()
	d, err := w.LookupUserAgent(reloadTestUA)
	require.NoError(t, err)
	defer d.Destroy()
	id, err := d.GetDeviceID()
	require.NoError(t, err)
	require.NotEmpty(t, id)
	return id
}

// fileState captures size and modification time, used to prove that a reload did or did not touch a file.
func fileState(t *testing.T, path string) (int64, time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Size(), info.ModTime()
}

// assertEngineUnchanged checks that the engine still serves the given data version and the same lookup result.
func assertEngineUnchanged(t *testing.T, w *wurfl.Wurfl, info string, deviceID string) {
	t.Helper()
	assert.Equal(t, info, w.GetInfo(), "engine data changed after a failed reload")
	assert.Equal(t, deviceID, lookupDeviceID(t, w), "lookup result changed after a failed reload")
}

func TestWurfl_ReloadRoot_CurrentRoot(t *testing.T) {
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	info, deviceID := w.GetInfo(), lookupDeviceID(t, w)
	loadTime := w.GetLastLoadTime()
	size, mtime := fileState(t, root)

	// load time has a one second resolution: wait so a real reload is visible in GetLastLoadTime
	time.Sleep(1100 * time.Millisecond)
	// an empty newRoot reloads the root set at Create
	require.NoError(t, w.ReloadRoot(""))

	assert.NotEqual(t, loadTime, w.GetLastLoadTime(), "an empty newRoot must actually reload the engine")
	assertEngineUnchanged(t, w, info, deviceID)
	newSize, newMtime := fileState(t, root)
	assert.Equal(t, size, newSize, "reloading the current root must not rewrite it")
	assert.Equal(t, mtime, newMtime, "reloading the current root must not rewrite it")
}

func TestWurfl_ReloadRoot_CurrentRootReplacedOnDisk(t *testing.T) {
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	deviceID := lookupDeviceID(t, w)

	// another process (e.g. a sidecar) overwrites the root file in place
	newZip := zipOf(t, markedXML(t, "ROOT_REPLACED_ON_DISK"))
	require.NoError(t, os.WriteFile(root, newZip, 0o644))
	assert.NotContains(t, w.GetInfo(), "ROOT_REPLACED_ON_DISK", "the engine must not see the new file before a reload")

	require.NoError(t, w.ReloadRoot(""))

	assert.Contains(t, w.GetInfo(), "ROOT_REPLACED_ON_DISK")
	assert.True(t, strings.HasPrefix(w.GetInfo(), "Root:"+root+":"), "a file reload must report the root path")
	assert.Equal(t, deviceID, lookupDeviceID(t, w))
	got, err := os.ReadFile(root)
	require.NoError(t, err)
	assert.Equal(t, newZip, got, "reloading the current root must not rewrite it")
}

func TestWurfl_ReloadRoot_CurrentRootBroken(t *testing.T) {
	tests := []struct {
		name   string
		damage func(t *testing.T, root string) // damages the root file after Create
	}{
		{name: "missing", damage: func(t *testing.T, root string) { require.NoError(t, os.Remove(root)) }},
		{name: "corrupted", damage: func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(root, []byte("this is not a zip archive"), 0o644))
		}},
		{name: "truncated", damage: func(t *testing.T, root string) {
			_, zipData, _ := loadReloadTestData(t)
			require.NoError(t, os.WriteFile(root, zipData[:len(zipData)/2], 0o644))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := tempRoot(t)
			w := newReloadEngine(t, root, nil)
			info, deviceID := w.GetInfo(), lookupDeviceID(t, w)

			tt.damage(t, root)
			require.Error(t, w.ReloadRoot(""))

			// a failed reload keeps serving the data loaded at Create
			assertEngineUnchanged(t, w, info, deviceID)
		})
	}
}

func TestWurfl_ReloadRoot_NewFile(t *testing.T) {
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	deviceID := lookupDeviceID(t, w)

	newZip := zipOf(t, markedXML(t, "RELOAD_ROOT_NEW_FILE"))
	newRoot := filepath.Join(t.TempDir(), "wurfl-new.zip")
	require.NoError(t, os.WriteFile(newRoot, newZip, 0o644))

	require.NoError(t, w.ReloadRoot(newRoot))

	assert.Contains(t, w.GetInfo(), "RELOAD_ROOT_NEW_FILE", "engine is not serving the new data file")
	assert.Equal(t, deviceID, lookupDeviceID(t, w))

	// the new file replaces the root, so the next ReloadRoot("") keeps the new data
	rootData, err := os.ReadFile(root)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(newZip, rootData), "root file was not replaced with the new data file")
	_, err = os.Stat(newRoot)
	assert.True(t, os.IsNotExist(err), "new data file should have been moved over the root")

	require.NoError(t, w.ReloadRoot(""))
	assert.Contains(t, w.GetInfo(), "RELOAD_ROOT_NEW_FILE")
}

func TestWurfl_ReloadRoot_Errors(t *testing.T) {
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	info, deviceID := w.GetInfo(), lookupDeviceID(t, w)
	size, mtime := fileState(t, root)
	dir := t.TempDir()

	garbageZip := filepath.Join(dir, "garbage.zip")
	require.NoError(t, os.WriteFile(garbageZip, []byte("this is not a zip archive"), 0o644))
	validGz := filepath.Join(dir, "wurfl.xml.gz")
	require.NoError(t, os.WriteFile(validGz, gzOf(t, markedXML(t, "WRONG_EXTENSION")), 0o644))

	tests := []struct {
		name    string
		newRoot string
		wantErr error // nil means any error is accepted
	}{
		{name: "different extension", newRoot: validGz, wantErr: wurfl.ErrInvalidParameter},
		{name: "no extension", newRoot: filepath.Join(dir, "wurfl"), wantErr: wurfl.ErrInvalidParameter},
		{name: "missing file", newRoot: filepath.Join(dir, "missing.zip")},
		{name: "corrupted file", newRoot: garbageZip},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := w.ReloadRoot(tt.newRoot)
			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			// a failed reload keeps the previous engine and leaves the root file alone
			assertEngineUnchanged(t, w, info, deviceID)
			newSize, newMtime := fileState(t, root)
			assert.Equal(t, size, newSize)
			assert.Equal(t, mtime, newMtime)
		})
	}
}

func TestWurfl_ReloadRoot_RootNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	info, deviceID := w.GetInfo(), lookupDeviceID(t, w)

	newRoot := filepath.Join(t.TempDir(), "wurfl-new.zip")
	require.NoError(t, os.WriteFile(newRoot, zipOf(t, markedXML(t, "ROOT_NOT_WRITABLE")), 0o644))

	// the new file is valid, but it cannot replace the root in a read-only directory
	rootDir := filepath.Dir(root)
	require.NoError(t, os.Chmod(rootDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(rootDir, 0o755) })

	err := w.ReloadRoot(newRoot)
	assert.ErrorIs(t, err, wurfl.ErrInternal)
	assertEngineUnchanged(t, w, info, deviceID)
	_, statErr := os.Stat(newRoot)
	assert.NoError(t, statErr, "the new data file must be left in place when the reload fails")
}

func TestWurfl_ReloadRootFromMemory_Formats(t *testing.T) {
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	deviceID := lookupDeviceID(t, w)
	size, mtime := fileState(t, root)

	tests := []struct {
		name   string
		format int
		data   func(xml []byte) []byte
	}{
		{name: "zip", format: wurfl.WurflUpdaterDataFormatZip, data: func(x []byte) []byte { return zipOf(t, x) }},
		{name: "gz", format: wurfl.WurflUpdaterDataFormatGz, data: func(x []byte) []byte { return gzOf(t, x) }},
		{name: "plain", format: wurfl.WurflUpdaterDataFormatPlain, data: func(x []byte) []byte { return x }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// a different marker per format proves each reload really switched to its own data
			marker := "FROM_MEMORY_" + strings.ToUpper(tt.name)
			require.NoError(t, w.ReloadRootFromMemory(tt.data(markedXML(t, marker)), tt.format))

			assert.Contains(t, w.GetInfo(), marker)
			assert.Equal(t, deviceID, lookupDeviceID(t, w))
			// after a memory reload GetInfo shows LOAD_FROM_MEMORY in place of the root path
			assert.True(t, strings.HasPrefix(w.GetInfo(), "Root:LOAD_FROM_MEMORY:"), "GetInfo: %s", w.GetInfo())

			// a memory reload performs no file I/O: the root file is left untouched
			newSize, newMtime := fileState(t, root)
			assert.Equal(t, size, newSize)
			assert.Equal(t, mtime, newMtime)
		})
	}

	// the root file still holds the original data, so reloading it from disk drops the in-memory data
	require.NoError(t, w.ReloadRoot(""))
	assert.NotContains(t, w.GetInfo(), "FROM_MEMORY_")
	assert.True(t, strings.HasPrefix(w.GetInfo(), "Root:"+root+":"), "GetInfo: %s", w.GetInfo())
}

func TestWurfl_ReloadRootFromMemory_InstalledZip(t *testing.T) {
	// the unmodified wurfl.zip read from disk, as an application would download it
	_, zipData, _ := loadReloadTestData(t)
	root := tempRoot(t)
	w := newReloadEngine(t, root, nil)
	info, deviceID := w.GetInfo(), lookupDeviceID(t, w)
	lastUpdated := w.GetLastUpdated()

	require.NoError(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip))

	// same data version: only the root part of GetInfo changes, to LOAD_FROM_MEMORY
	dataInfo := strings.TrimPrefix(info, "Root:"+root)
	assert.Equal(t, "Root:LOAD_FROM_MEMORY"+dataInfo, w.GetInfo())
	assert.Equal(t, lastUpdated, w.GetLastUpdated())
	assert.Equal(t, deviceID, lookupDeviceID(t, w))
}

func TestWurfl_ReloadRootFromMemory_UpdatesLastLoadTime(t *testing.T) {
	_, zipData, _ := loadReloadTestData(t)
	w := newReloadEngine(t, tempRoot(t), nil)
	before := w.GetLastLoadTime()
	require.NotEmpty(t, before)

	// load time has a one second resolution
	time.Sleep(1100 * time.Millisecond)
	require.NoError(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip))

	assert.NotEqual(t, before, w.GetLastLoadTime())
}

func TestWurfl_ReloadRootFromMemory_Errors(t *testing.T) {
	_, zipData, xmlData := loadReloadTestData(t)
	w := newReloadEngine(t, tempRoot(t), nil)
	info, deviceID := w.GetInfo(), lookupDeviceID(t, w)
	gzData := gzOf(t, xmlData)

	tests := []struct {
		name    string
		data    []byte
		format  int
		wantErr error // nil means any error is accepted
	}{
		{name: "nil data", data: nil, format: wurfl.WurflUpdaterDataFormatZip, wantErr: wurfl.ErrInvalidParameter},
		{name: "empty data", data: []byte{}, format: wurfl.WurflUpdaterDataFormatZip, wantErr: wurfl.ErrInvalidParameter},
		{name: "negative format", data: zipData, format: -1, wantErr: wurfl.ErrInvalidParameter},
		{name: "unknown format", data: zipData, format: 99, wantErr: wurfl.ErrInvalidParameter},
		{name: "zip data declared as gz", data: zipData, format: wurfl.WurflUpdaterDataFormatGz},
		{name: "gz data declared as zip", data: gzData, format: wurfl.WurflUpdaterDataFormatZip},
		{name: "zip data declared as plain", data: zipData, format: wurfl.WurflUpdaterDataFormatPlain},
		{name: "garbage zip", data: []byte("this is not a zip archive"), format: wurfl.WurflUpdaterDataFormatZip},
		{name: "garbage gz", data: []byte("this is not a gzip stream"), format: wurfl.WurflUpdaterDataFormatGz},
		{name: "truncated zip", data: zipData[:len(zipData)/2], format: wurfl.WurflUpdaterDataFormatZip},
		{name: "truncated gz", data: gzData[:len(gzData)/2], format: wurfl.WurflUpdaterDataFormatGz},
		{name: "truncated plain", data: xmlData[:len(xmlData)/2], format: wurfl.WurflUpdaterDataFormatPlain},
		{name: "not wurfl xml", data: []byte(`<?xml version="1.0"?><other/>`), format: wurfl.WurflUpdaterDataFormatPlain},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := w.ReloadRootFromMemory(tt.data, tt.format)
			require.Error(t, err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			}
			// a failed reload keeps serving the previous data
			assertEngineUnchanged(t, w, info, deviceID)
		})
	}
}

func TestWurfl_ReloadRootFromMemory_BufferNotRetained(t *testing.T) {
	w := newReloadEngine(t, tempRoot(t), nil)
	deviceID := lookupDeviceID(t, w)

	data := markedXML(t, "BUFFER_NOT_RETAINED")
	require.NoError(t, w.ReloadRootFromMemory(data, wurfl.WurflUpdaterDataFormatPlain))

	// overwrite and release the buffer: the engine must not depend on it any more
	for i := range data {
		data[i] = 0
	}
	runtime.GC()

	assert.Contains(t, w.GetInfo(), "BUFFER_NOT_RETAINED")
	assert.Equal(t, deviceID, lookupDeviceID(t, w))
	d, err := w.LookupDeviceID(deviceID)
	require.NoError(t, err)
	defer d.Destroy()
	assert.NotEmpty(t, d.GetCapability("brand_name"))
}

func TestWurfl_ReloadRootFromMemory_DeviceSurvivesReload(t *testing.T) {
	_, zipData, _ := loadReloadTestData(t)
	w := newReloadEngine(t, tempRoot(t), nil)

	// a device obtained before the reload must stay usable after it
	d, err := w.LookupUserAgent(reloadTestUA)
	require.NoError(t, err)
	brand := d.GetCapability("brand_name")
	require.NotEmpty(t, brand)

	require.NoError(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip))

	assert.Equal(t, brand, d.GetCapability("brand_name"), "device from the old engine must stay readable")
	id, err := d.GetDeviceID()
	assert.NoError(t, err)
	assert.NotEmpty(t, id)
	d.Destroy()

	assert.Equal(t, id, lookupDeviceID(t, w))
}

func TestWurfl_ReloadRootFromMemory_ConcurrentLookups(t *testing.T) {
	_, zipData, _ := loadReloadTestData(t)
	w := newReloadEngine(t, tempRoot(t), nil)
	deviceID := lookupDeviceID(t, w)

	// lookups keep running on several goroutines while the engine is reloaded twice (reloads themselves stay sequential)
	var stop atomic.Bool
	var lookups, failures atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				d, err := w.LookupUserAgent(reloadTestUA)
				if err != nil {
					failures.Add(1)
					continue
				}
				id, err := d.GetDeviceID()
				if err != nil || id != deviceID || d.GetCapability("brand_name") == "" {
					failures.Add(1)
				}
				d.Destroy()
				lookups.Add(1)
			}
		}()
	}

	for i := 0; i < 2; i++ {
		assert.NoError(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip))
	}
	stop.Store(true)
	wg.Wait()

	assert.Positive(t, lookups.Load(), "no lookup ran during the reloads")
	assert.Zero(t, failures.Load(), "lookups failed or returned a different device during the reloads")
}

func TestWurfl_Reload_DestroyedEngine(t *testing.T) {
	_, zipData, _ := loadReloadTestData(t)
	w, err := wurfl.Create(tempRoot(t), nil, nil, -1, wurfl.WurflCacheProviderLru, "10000")
	require.NoError(t, err)
	w.Destroy()

	assert.ErrorIs(t, w.ReloadRoot(""), wurfl.ErrInvalidHandle)
	assert.ErrorIs(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip), wurfl.ErrInvalidHandle)
}

func TestWurfl_Create_PatchesFromFile(t *testing.T) {
	// without options patches behave as before: re-read from disk on every file reload, rejected by memory reloads
	_, zipData, _ := loadReloadTestData(t)
	patch := filepath.Join(t.TempDir(), "patch.xml")
	writeTestPatch(t, patch, "PatchV1")
	w := newReloadEngine(t, tempRoot(t), []string{patch})
	assert.Equal(t, "PatchV1", patchedBrand(t, w))

	writeTestPatch(t, patch, "PatchV2")
	require.NoError(t, w.ReloadRoot(""))
	assert.Equal(t, "PatchV2", patchedBrand(t, w), "file reload must re-read the patch from disk")

	info := w.GetInfo()
	err := w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip)
	assert.ErrorIs(t, err, wurfl.ErrInputOutputFailure, "memory reload must reject patches added without the option")
	assert.Equal(t, info, w.GetInfo())
	assert.Equal(t, "PatchV2", patchedBrand(t, w))

	require.NoError(t, os.Remove(patch))
	assert.ErrorIs(t, w.ReloadRoot(""), wurfl.ErrInputOutputFailure, "file reload must fail when the patch is gone")
	assert.Equal(t, "PatchV2", patchedBrand(t, w))
}

func TestWurfl_Create_WithPatchesReloadableFromMemory(t *testing.T) {
	patch := filepath.Join(t.TempDir(), "patch.xml")
	writeTestPatch(t, patch, "PatchV1")
	w := newReloadEngine(t, tempRoot(t), []string{patch}, wurfl.WithPatchesReloadableFromMemory())
	deviceID := lookupDeviceID(t, w)
	assert.Equal(t, "PatchV1", patchedBrand(t, w))

	// memory reload reapplies the patch kept in memory
	require.NoError(t, w.ReloadRootFromMemory(zipOf(t, markedXML(t, "PATCHED_FROM_MEMORY")), wurfl.WurflUpdaterDataFormatZip))
	assert.Contains(t, w.GetInfo(), "PATCHED_FROM_MEMORY")
	assert.Equal(t, "PatchV1", patchedBrand(t, w))
	assert.Equal(t, deviceID, lookupDeviceID(t, w))

	// the patch was read once by Create: edits on disk are ignored by file reloads too
	writeTestPatch(t, patch, "PatchV2")
	require.NoError(t, w.ReloadRoot(""))
	assert.Equal(t, "PatchV1", patchedBrand(t, w))
	assert.NotContains(t, w.GetInfo(), "PATCHED_FROM_MEMORY")

	// with the patch file gone, both kinds of reload keep working
	require.NoError(t, os.Remove(patch))
	require.NoError(t, w.ReloadRoot(""))
	assert.Equal(t, "PatchV1", patchedBrand(t, w))
	require.NoError(t, w.ReloadRootFromMemory(gzOf(t, markedXML(t, "PATCH_FILE_GONE")), wurfl.WurflUpdaterDataFormatGz))
	assert.Contains(t, w.GetInfo(), "PATCH_FILE_GONE")
	assert.Equal(t, "PatchV1", patchedBrand(t, w))
}

func TestWurfl_Create_MissingPatch(t *testing.T) {
	// a missing patch fails Create with the same error with or without the option
	root := tempRoot(t)
	missing := filepath.Join(t.TempDir(), "missing-patch.xml")

	for _, opts := range [][]wurfl.CreateOption{nil, {wurfl.WithPatchesReloadableFromMemory()}} {
		w, err := wurfl.Create(root, []string{missing}, nil, -1, wurfl.WurflCacheProviderLru, "10000", opts...)
		assert.Nil(t, w)
		assert.ErrorIs(t, err, wurfl.ErrInputOutputFailure, "options: %d", len(opts))

		// an empty patch path is rejected
		w, err = wurfl.Create(root, []string{""}, nil, -1, wurfl.WurflCacheProviderLru, "10000", opts...)
		assert.Nil(t, w)
		assert.ErrorIs(t, err, wurfl.ErrInvalidParameter, "options: %d", len(opts))
	}
}

func TestWurfl_Create_Options(t *testing.T) {
	_, zipData, _ := loadReloadTestData(t)
	root := tempRoot(t)

	tests := []struct {
		name string
		opts []wurfl.CreateOption
	}{
		{name: "nil option is ignored", opts: []wurfl.CreateOption{nil}},
		{name: "option without patches", opts: []wurfl.CreateOption{wurfl.WithPatchesReloadableFromMemory()}},
		{name: "option passed twice", opts: []wurfl.CreateOption{wurfl.WithPatchesReloadableFromMemory(), wurfl.WithPatchesReloadableFromMemory()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newReloadEngine(t, root, nil, tt.opts...)
			deviceID := lookupDeviceID(t, w)
			require.NoError(t, w.ReloadRootFromMemory(zipData, wurfl.WurflUpdaterDataFormatZip))
			assert.Equal(t, deviceID, lookupDeviceID(t, w))
		})
	}
}
