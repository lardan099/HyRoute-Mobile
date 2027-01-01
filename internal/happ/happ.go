// Package happ decrypts happ:// share links into the subscription URL
// they carry, so subscriptions handed out for the Happ app work in
// HyRoute directly.
//
// The codec ships as an opaque data bundle (keys.bin) unpacked by
// keys.go; treat it as a vendored dependency, out of scope for reviews
// and refactors. A link of an unknown format (a newer Happ) is refused
// with an error, never guessed.
package happ

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/crypto/chacha20poly1305"
)

// decryptFailed prefixes every error of this package: the UI shows it
// as is, and the mobile layer maps it to its own message.
var decryptFailed = errors.New("не удалось расшифровать ссылку happ://")

// Decrypt decrypts a happ:// link and returns what it carries: the
// subscription URL.
func Decrypt(link string) (string, error) {
	t := strings.TrimSpace(link)
	rest, ok := strings.CutPrefix(t, "happ://")
	if !ok {
		return "", fmt.Errorf("%w: это не ссылка happ://", decryptFailed)
	}
	kind, payload, _ := strings.Cut(rest, "/")
	var (
		url string
		err error
	)
	switch strings.ToLower(kind) {
	case "crypt":
		url, err = decryptCrypt(0, payload)
	case "crypt2":
		url, err = decryptCrypt(1, payload)
	case "crypt3":
		url, err = decryptCrypt(2, payload)
	case "crypt4":
		url, err = decryptCrypt(3, payload)
	case "crypt5":
		url, err = decryptCrypt5(payload)
	default:
		return "", fmt.Errorf("%w: неизвестный формат %q", decryptFailed, kind)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %v", decryptFailed, err)
	}
	return url, nil
}

// Resolve returns the subscription URL for a happ:// link, and raw
// unchanged for any other link (the caller then treats it as usual).
// Only a happ:// link that does not decrypt is an error.
func Resolve(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(t), "happ://") {
		return raw, nil
	}
	url, err := Decrypt(t)
	if err != nil {
		return "", err
	}
	lower := strings.ToLower(url)
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
		return "", fmt.Errorf("%w: в ссылке зашит не адрес подписки", decryptFailed)
	}
	return url, nil
}

// Matches reports whether raw is a happ:// link that resolves to url:
// a subscription saved by its happ link is the same as one saved by the
// link decrypted out of it.
func Matches(raw, url string) bool {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "happ://") {
		return false
	}
	resolved, err := Resolve(raw)
	return err == nil && resolved == url
}

// decryptCrypt decrypts a crypt…crypt4 link with its single PKCS#1
// key: the payload is the URL, RSA PKCS#1 v1.5 encrypted in blocks of
// the key's size.
func decryptCrypt(ordinal int, payload string) (string, error) {
	key, err := cryptKey(ordinal)
	if err != nil {
		return "", err
	}
	cipher, err := decodeBase64(payload)
	if err != nil {
		return "", err
	}
	size := key.Size()
	if len(cipher) == 0 || len(cipher)%size != 0 {
		return "", errors.New("неверная длина ссылки")
	}
	plain := make([]byte, 0, len(cipher))
	for off := 0; off < len(cipher); off += size {
		block, err := rsa.DecryptPKCS1v15(nil, key, cipher[off:off+size])
		if err != nil {
			return "", errors.New("ссылка повреждена")
		}
		plain = append(plain, block...)
	}
	return string(plain), nil
}

// decryptCrypt5 decrypts a crypt5 link directly: the payload is
// block-shuffled base64; its first and last four bytes name the key;
// the body holds an RSA-encrypted ChaCha20-Poly1305 key and the
// encrypted URL. Both the legacy and the newer salted layout are read.
func decryptCrypt5(payload string) (string, error) {
	shuffled := swapBlockHalves([]byte(payload))
	if len(shuffled) < 8 {
		return "", errors.New("ссылка слишком короткая")
	}
	marker := string(shuffled[:4]) + string(shuffled[len(shuffled)-4:])
	key, err := crypt5Key(marker)
	if err != nil {
		return "", err
	}
	body := shuffled[4 : len(shuffled)-4]
	// A digit at body[12] begins the segment length of the legacy
	// layout; anything else means the newer salted one. Both are tried.
	salted := len(body) > 12 && (body[12] < '0' || body[12] > '9')
	var firstErr error
	for _, try := range []bool{salted, !salted} {
		url, err := decryptCrypt5Body(body, key, try)
		if err == nil {
			return url, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return "", firstErr
}

// decryptCrypt5Body decrypts the body of a crypt5 link in one layout.
func decryptCrypt5Body(body []byte, key *rsa.PrivateKey, salted bool) (string, error) {
	if len(body) < 13 {
		return "", errors.New("ссылка слишком короткая")
	}
	nonce := body[:12]
	lengthStart := 12
	var salt []byte
	if salted {
		if len(body) < 22 {
			return "", errors.New("ссылка слишком короткая")
		}
		salt = body[14:22]
		lengthStart = 22
	}
	end := lengthStart
	for end < len(body) && body[end] >= '0' && body[end] <= '9' {
		end++
	}
	if end == lengthStart {
		return "", errors.New("нет длины сегмента")
	}
	segment, err := strconv.Atoi(string(body[lengthStart:end]))
	if err != nil {
		return "", errors.New("неверная длина сегмента")
	}
	packed := body[end:]
	if len(packed) == 0 || segment > len(packed)-1 {
		return "", errors.New("сегмент оборван")
	}
	encryptedURL := string(packed[1 : segment+1])
	rsaCipher, err := decodeBase64(string(packed[segment+1:]))
	if err != nil {
		return "", err
	}
	rsaPlain, err := rsa.DecryptPKCS1v15(nil, key, rsaCipher)
	if err != nil {
		return "", errors.New("ссылка повреждена")
	}
	chachaKey, err := decodeBase64(string(swapAdjacent(rsaPlain)))
	if err != nil {
		return "", err
	}
	if len(chachaKey) != chacha20poly1305.KeySize {
		return "", fmt.Errorf("неверная длина ключа: %d", len(chachaKey))
	}
	if salt != nil {
		for i := range chachaKey {
			chachaKey[i] ^= salt[i%len(salt)]
		}
	}
	ciphertext, err := decodeBase64(encryptedURL)
	if err != nil {
		return "", err
	}
	aead, err := chacha20poly1305.New(chachaKey)
	if err != nil {
		return "", err
	}
	intermediate, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("проверка целостности не прошла")
	}
	plain, err := decodeBase64(string(swapAdjacent(intermediate)))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// swapAdjacent swaps every pair of neighbouring bytes: ABCD → BADC.
func swapAdjacent(b []byte) []byte {
	out := slices.Clone(b)
	for i := 0; i+1 < len(out); i += 2 {
		out[i], out[i+1] = out[i+1], out[i]
	}
	return out
}

// swapBlockHalves swaps the halves of every complete four-byte block:
// ABCD → CDAB. The transform is its own inverse.
func swapBlockHalves(b []byte) []byte {
	out := slices.Clone(b)
	full := len(out) - len(out)%4
	for i := 0; i+4 <= full; i += 4 {
		out[i], out[i+2] = out[i+2], out[i]
		out[i+1], out[i+3] = out[i+3], out[i+1]
	}
	return out
}

// decodeBase64 reads standard and URL alphabets, with or without
// padding, ignoring line breaks.
func decodeBase64(s string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	clean = strings.NewReplacer("-", "+", "_", "/").Replace(clean)
	clean = strings.TrimRight(clean, "=")
	if pad := len(clean) % 4; pad != 0 {
		clean += strings.Repeat("=", 4-pad)
	}
	b, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return nil, errors.New("неверный base64")
	}
	return b, nil
}

// Keys are parsed once, on first use.

const cryptGenerations = 4 // crypt…crypt4

var (
	once       sync.Once
	cryptKeys  [cryptGenerations]*rsa.PrivateKey
	crypt5Map  map[string]*rsa.PrivateKey
	keyParseEr error
)

func cryptKey(ordinal int) (*rsa.PrivateKey, error) {
	parseKeys()
	if keyParseEr != nil {
		return nil, keyParseEr
	}
	if ordinal < 0 || ordinal >= len(cryptKeys) || cryptKeys[ordinal] == nil {
		return nil, errors.New("нет ключа этого формата")
	}
	return cryptKeys[ordinal], nil
}

func crypt5Key(marker string) (*rsa.PrivateKey, error) {
	parseKeys()
	if keyParseEr != nil {
		return nil, keyParseEr
	}
	key, ok := crypt5Map[marker]
	if !ok {
		return nil, errors.New("неизвестный ключ ссылки (новая версия Happ?)")
	}
	return key, nil
}

func parseKeys() {
	once.Do(func() {
		pkcs1, crypt5, err := loadBundle()
		if err != nil {
			keyParseEr = err
			return
		}
		if len(pkcs1) != cryptGenerations {
			keyParseEr = errors.New("бандл ключей неполный")
			return
		}
		for i, b64 := range pkcs1 {
			der, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				keyParseEr = err
				return
			}
			key, err := x509.ParsePKCS1PrivateKey(der)
			if err != nil {
				keyParseEr = err
				return
			}
			cryptKeys[i] = key
		}
		crypt5Map = make(map[string]*rsa.PrivateKey, len(crypt5))
		for marker, b64 := range crypt5 {
			der, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				keyParseEr = err
				return
			}
			key, err := x509.ParsePKCS8PrivateKey(der)
			if err != nil {
				keyParseEr = err
				return
			}
			rsaKey, ok := key.(*rsa.PrivateKey)
			if !ok {
				keyParseEr = errors.New("ключ crypt5 не RSA")
				return
			}
			crypt5Map[marker] = rsaKey
		}
	})
}
