package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/scrypt"
)

// Password hashing parameters. These match the legacy Node.js implementation
// (scrypt N=16384, r=8, p=1, 32-byte key) so migrated credentials keep the same
// cost profile; the storage format is self-describing so parameters can be
// upgraded later without breaking old hashes.
const (
	scryptN      = 16384
	scryptR      = 8
	scryptP      = 1
	scryptKeyLen = 32
)

// legacySalt is the fixed salt the Node.js server used for its cookie token. It
// is only used to recognise/verify legacy values, never for new hashes.
const legacySalt = "token-monitor-server-key"

// HashPassword returns a self-describing scrypt hash:
// scrypt$N$r$p$<base64 salt>$<base64 hash>.
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	key, err := scrypt.Key([]byte(password), salt, scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return "", fmt.Errorf("derive key: %w", err)
	}
	return fmt.Sprintf("scrypt$%d$%d$%d$%s$%s", scryptN, scryptR, scryptP,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks a plaintext password against a stored encoded hash.
func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "scrypt" {
		return false
	}
	n, err1 := strconv.Atoi(parts[1])
	r, err2 := strconv.Atoi(parts[2])
	p, err3 := strconv.Atoi(parts[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return false
	}
	got, err := scrypt.Key([]byte(password), salt, n, r, p, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// LegacyTokenHash reproduces the legacy server's cookie token derivation:
// hex(scrypt(password, legacySalt, 32, N=16384, r=8, p=1)). It exists only so a
// rolling migration can recognise sessions issued by the Node.js process.
func LegacyTokenHash(password string) string {
	key, err := scrypt.Key([]byte(password), []byte(legacySalt), scryptN, scryptR, scryptP, scryptKeyLen)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", key)
}

// ConstantTimeEqual compares two strings without leaking length-timing.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
