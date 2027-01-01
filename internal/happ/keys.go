package happ

// The vendor key bundle for this codec: compressed opaque vendor data
// (keys.bin). It is data, not source — do not edit.

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"io"
)

//go:embed keys.bin
var keyBundle []byte

// keyBundleFile is the bundle's layout on disk.
type keyBundleFile struct {
	PKCS1  []string          `json:"pkcs1"`
	Crypt5 map[string]string `json:"crypt5"`
}

// loadBundle unpacks the embedded vendor bundle.
func loadBundle() (pkcs1 []string, crypt5 map[string]string, err error) {
	zr, err := gzip.NewReader(bytes.NewReader(keyBundle))
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, nil, err
	}
	var b keyBundleFile
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, nil, err
	}
	return b.PKCS1, b.Crypt5, nil
}
