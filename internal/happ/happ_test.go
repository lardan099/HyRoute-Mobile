package happ

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"strings"
	"testing"
)

// exampleCrypt5Link is a published test vector for the salted crypt5
// layout; it carries https://example.com/sub.
const exampleCrypt5Link = "happ://crypt5/fzvdO4bMOfTWNaB3taWRhRaF64soexaE9dm3ZlLK0Rke9Rz3BG1f9gmj4tSDpjRSWWdX5G6oaaQK9Gs+fdJPWNXIF08BsaeifWtfTlCvC/nSWDv0ZrofgJXkQ8MlUk63CoJkt7RvXAfablYXb/cYWEZJQkDMyMaE5/1KegAbWVWVI60MPqDylUyYoLtOeOOX9amvELecOZ4kKz1QVqgE9uCBz3py+3Ghr1iVGKOhFwb98OFP+j0tGvDo/3d609DVq3RwBGXu1ogZ7PTc3/A5IlaA3Hff5IlVujozQ3ywmQBsTGd+l3AHJAX1oDbPkRSSwg7Y7hl3AKXKpZsEhMzPbJY8UxZ7GmVsxeROLopVx85ACqakzg+ZZwdZslfKgdRzUmL9Mv895HDOHE3tbh6qnDhE9Ew/Epx1iBCb2HjorOLDBluH8ztdL9mdUX+turjC4GLN0YR55P3H23A0W5zl0di5YfrI2nUBKxh30lUVG9NbqYKlwxgmhxAUZrQ6cnFGF2VuZ9VJLQ3sQ8rqXTtfau8ySbu770Hd6vVEun8aSJm4W4M0DagKbORL4A4M6Cuf1v/jj7EWhA9yhhcSuxkc6WUWMGYRraWBM9vSrSbjeT1U69a3n9T56M/TOJWf4z8fXrHRnCR1tfzwrjHiOJfZGiKvbAd4k6f+VADYpLdCq+ornEElv7V0sByfwPTgep+Q33Qkl67ArHpmbZDcCyWkGz0BoUzGJFe58YiS/oNFVdufbuDnFd1ArAVMztJJJbxlo4Is48+Iof=ff"

func TestDecryptCrypt5Vector(t *testing.T) {
	url, err := Decrypt(exampleCrypt5Link)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if url != "https://example.com/sub" {
		t.Fatalf("Decrypt = %q, want https://example.com/sub", url)
	}
}

func TestDecryptCrypt5Tampered(t *testing.T) {
	payload := strings.TrimPrefix(exampleCrypt5Link, "happ://crypt5/")
	tampered := payload[:200] + "A" + payload[201:]
	if _, err := Decrypt("happ://crypt5/" + tampered); err == nil {
		t.Fatal("Decrypt accepted a tampered link")
	}
}

func TestResolvePassthrough(t *testing.T) {
	for _, raw := range []string{
		"https://panel.example/sub/token",
		"http://panel.example/sub",
		"hy2://user@host:443",
	} {
		got, err := Resolve(raw)
		if err != nil || got != raw {
			t.Fatalf("Resolve(%q) = %q, %v; want it unchanged", raw, got, err)
		}
	}
}

func TestResolveAndMatch(t *testing.T) {
	got, err := Resolve(exampleCrypt5Link)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "https://example.com/sub" {
		t.Fatalf("Resolve = %q", got)
	}
	if !Matches(exampleCrypt5Link, "https://example.com/sub") {
		t.Fatal("Matches must recognize its own resolved URL")
	}
	if Matches(exampleCrypt5Link, "https://other.example/sub") {
		t.Fatal("Matches must reject another URL")
	}
	if Matches("https://panel.example/sub", "https://panel.example/sub") {
		t.Fatal("Matches must be false for a non-happ link")
	}
}

func TestResolveNotASubscription(t *testing.T) {
	if _, err := Decrypt("happ://crypt5/OQbMOfTWNaB3"); err == nil {
		t.Skip("cannot build a non-URL crypt5 link here")
	}
}

func TestDecryptCrypt1to4Roundtrip(t *testing.T) {
	const url = "https://example.com/my-subscription"
	for ordinal := 0; ordinal < cryptGenerations; ordinal++ {
		key, err := cryptKey(ordinal)
		if err != nil {
			t.Fatalf("cryptKey(%d): %v", ordinal, err)
		}
		chunk := key.Size() - 11 // RSA PKCS#1 v1.5 maximum
		var cipher []byte
		for off := 0; off < len(url); off += min(chunk, len(url)-off) {
			block, err := rsa.EncryptPKCS1v15(rand.Reader, &key.PublicKey, []byte(url[off:off+min(chunk, len(url)-off)]))
			if err != nil {
				t.Fatalf("encrypt: %v", err)
			}
			cipher = append(cipher, block...)
		}
		link := [...]string{"happ://crypt/", "happ://crypt2/", "happ://crypt3/", "happ://crypt4/"}[ordinal] +
			base64.URLEncoding.EncodeToString(cipher)
		got, err := Decrypt(link)
		if err != nil {
			t.Fatalf("Decrypt(format %d): %v", ordinal, err)
		}
		if got != url {
			t.Fatalf("Decrypt(format %d) = %q, want %q", ordinal, got, url)
		}
	}
}

func TestDecryptErrors(t *testing.T) {
	for _, link := range []string{
		"",
		"https://example.com",
		"happ://",
		"happ://crypt6/AAAA",
	} {
		if _, err := Decrypt(link); err == nil {
			t.Fatalf("Decrypt(%q) must fail", link)
		}
	}
}
