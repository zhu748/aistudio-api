package api

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"aistudioapi/internal/accounts"
)

// Secrets are separate from the editable/exportable YAML and are never
// inherited as environment variables by a subprocess. A deployment secret
// takes precedence over the UI and cannot be replaced through the API.
type githubCredential struct {
	value, source, path string
	seal                cipher.AEAD
}

var secretFormat = regexp.MustCompile(`^[A-Za-z0-9._-]{12,512}$`)

func readUpdateSecret(dir, name string) (string, error) {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return "", errors.New("unavailable secret")
	}
	return strings.TrimSpace(string(b)), nil
}

func loadGithubCredential(dir, secrets string, ephemeral bool) githubCredential {
	locked := githubCredential{source: "unavailable"}
	if token, err := readUpdateSecret(secrets, "aistudio-github-token"); err == nil {
		if !secretFormat.MatchString(token) {
			return locked
		}
		return githubCredential{value: token, source: "managed"}
	} else if !os.IsNotExist(err) {
		return locked
	}
	if ephemeral {
		return githubCredential{source: "memory"}
	}
	keyText, err := readUpdateSecret(secrets, "aistudio-update-key")
	path := filepath.Join(dir, "github-update-token.enc")
	data, fileErr := readUpdateSecret(dir, "github-update-token.enc")
	if os.IsNotExist(err) && os.IsNotExist(fileErr) {
		return githubCredential{source: "memory"}
	}
	key, decodeErr := hex.DecodeString(keyText)
	if err != nil || decodeErr != nil || len(key) != 32 {
		return locked
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return locked
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return locked
	}
	c := githubCredential{source: "sealed", seal: seal, path: path}
	if os.IsNotExist(fileErr) {
		return c
	}
	var encrypted []byte
	if fileErr != nil || json.Unmarshal([]byte(data), &encrypted) != nil {
		return locked
	}
	raw, err := seal.Open(nil, nil, encrypted, []byte(upstreamRepo))
	if err != nil || !secretFormat.Match(raw) {
		return locked
	}
	c.value = string(raw)
	return c
}

func (c *githubCredential) set(token string) bool {
	if token != "" && !secretFormat.MatchString(token) {
		return false
	}
	switch c.source {
	case "sealed":
		if token == "" {
			if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
				return false
			}
		} else {
			encrypted := c.seal.Seal(nil, nil, []byte(token), []byte(upstreamRepo))
			if accounts.AtomicWriteJSON(c.path, encrypted, true) != nil {
				return false
			}
		}
	case "memory":
		// No independent deployment key: never put the token on disk.
	default:
		return false
	}
	c.value = token
	return true
}
