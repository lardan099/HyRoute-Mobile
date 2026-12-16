// xraypatch prepares a local replacement for the pinned Xray module.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	modulePath   = "github.com/xtls/xray-core"
	version      = "v1.260327.1-0.20261031132019-a4a3dff5b20c"
	connSHA256   = "d14c8699bc3c749ee0d186faebc0c8ae1fe56813854bfefc2c4d777fb6258c72"
	visionSHA256 = "2fbb0ccef9d4a6d81139976494289b349c26e8468076a491d5f80481136a2b84"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./tools/xraypatch <output-directory>")
	}
	moduleDir, err := prepareModule(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(moduleDir)
}

func prepareModule(outputDir string) (string, error) {
	cmd := exec.Command("go", "mod", "download", "-json", modulePath)
	cmd.Stderr = os.Stderr
	download, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("download Xray: %w\n%s", err, download)
	}
	var module struct {
		Dir     string
		Version string
	}
	if err := json.Unmarshal(download, &module); err != nil {
		return "", err
	}
	if module.Version != version || module.Dir == "" {
		return "", fmt.Errorf("Xray patch requires %s, found %s in %q", version, module.Version, module.Dir)
	}

	connPath := filepath.Join("transport", "internet", "hysteria", "conn.go")
	source, err := os.ReadFile(filepath.Join(module.Dir, connPath))
	if err != nil {
		return "", err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != connSHA256 {
		return "", fmt.Errorf("unexpected Xray conn.go checksum %s", got)
	}

	// Keep the manager's closure check and session scan under the same lock.
	// The session flag is also read by Write, which does not hold that lock.
	for _, change := range [][2]string{
		{"\t\"sync\"\n", "\t\"sync\"\n\t\"sync/atomic\"\n"},
		{"\tmutex  sync.Mutex\n\tclosed bool\n", "\tmutex  sync.Mutex\n\tclosed atomic.Bool\n"},
		{"if c.closed {", "if c.closed.Load() {"},
		{"if !udpConn.closed {\n\t\tudpConn.closed = true", "if !udpConn.closed.Swap(true) {"},
		{
			"\tfor range ticker.C {\n\t\tif m.closed {\n\t\t\treturn\n\t\t}\n\n\t\tm.RLock()",
			"\tfor range ticker.C {\n\t\tm.RLock()\n\t\tif m.closed {\n\t\t\tm.RUnlock()\n\t\t\treturn\n\t\t}\n",
		},
	} {
		before := []byte(change[0])
		if bytes.Count(source, before) != 1 {
			return "", errors.New("Xray patch context must match exactly once")
		}
		source = bytes.Replace(source, before, []byte(change[1]), 1)
	}

	outputDir, err = filepath.Abs(outputDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", err
	}
	moduleDir, err := os.MkdirTemp(outputDir, "xray-core-")
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(moduleDir, os.DirFS(module.Dir)); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(moduleDir, connPath), source, 0644); err != nil {
		return "", err
	}
	if err := patchVision(filepath.Join(moduleDir, "proxy", "proxy.go")); err != nil {
		return "", err
	}
	return moduleDir, nil
}

// Vision inspects packets from both directions using the same TLS detector.
// Serialize detection and the padding decisions based on it per connection.
// Neither the socket read nor the downstream write may run under this lock.
func patchVision(path string) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(source)); got != visionSHA256 {
		return fmt.Errorf("unexpected Xray proxy.go checksum %s", got)
	}
	for _, change := range [][2]string{
		{"\t\"strconv\"\n", "\t\"strconv\"\n\t\"sync\"\n"},
		{"type TrafficState struct {\n", "type TrafficState struct {\n\tfilterMu sync.Mutex\n"},
		{"\tif *withinPaddingBuffers || w.trafficState.NumberOfPacketToFilter > 0 {",
			"\tw.trafficState.filterMu.Lock()\n\tif *withinPaddingBuffers || w.trafficState.NumberOfPacketToFilter > 0 {"},
		{"\t\tXtlsFilterTls(buffer, w.trafficState, w.ctx)\n\t}",
			"\t\tXtlsFilterTls(buffer, w.trafficState, w.ctx)\n\t}\n\tw.trafficState.filterMu.Unlock()"},
		{"\tif w.trafficState.NumberOfPacketToFilter > 0 {\n\t\tXtlsFilterTls(mb,",
			"\tw.trafficState.filterMu.Lock()\n\tif w.trafficState.NumberOfPacketToFilter > 0 {\n\t\tXtlsFilterTls(mb,"},
		{"\tif err := w.Writer.WriteMultiBuffer(mb); err != nil {",
			"\tw.trafficState.filterMu.Unlock()\n\tif err := w.Writer.WriteMultiBuffer(mb); err != nil {"},
	} {
		before := []byte(change[0])
		if bytes.Count(source, before) != 1 {
			return errors.New("Xray Vision patch context must match exactly once")
		}
		source = bytes.Replace(source, before, []byte(change[1]), 1)
	}
	return os.WriteFile(path, source, 0644)
}
