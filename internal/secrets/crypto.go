package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"io"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/storage"
)

const EncryptionVersion int64 = 1
const MaxRecords = 1000
const MaxValueBytes = 8192
const MaxDescriptionBytes = 1024
const keyCheckText = "agentcomputer secrets key check v1"

// The key check is sealed with AES-GCM, so its stored length is the text plus the 16-byte tag.
const keyCheckCiphertextLen = len(keyCheckText) + 16

func readKey(path string) ([]byte, error) {
	f, err := storage.OpenPrivateFile(path)
	if err != nil {
		return nil, unavailable()
	}
	defer f.Close()
	key, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil || len(key) != 32 {
		return nil, unavailable()
	}
	return key, nil
}
func newCipher(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, unavailable()
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, unavailable()
	}
	return aead, nil
}

// Every component, including integer encodings, has a length prefix; domains
// distinguish the key check from record encryption.
func aad(databaseID, id, name string, version int64, keyCheck bool) []byte {
	enc := make([]byte, 8)
	binary.BigEndian.PutUint64(enc, uint64(EncryptionVersion))
	domain := "agentcomputer.secret.value"
	if keyCheck {
		domain = "agentcomputer.secret.key-check"
	}
	fields := [][]byte{[]byte(domain), []byte(databaseID), enc}
	if !keyCheck {
		v := make([]byte, 8)
		binary.BigEndian.PutUint64(v, uint64(version))
		fields = append(fields, []byte(id), []byte(name), v)
	}
	var result []byte
	for _, field := range fields {
		prefix := make([]byte, 4)
		binary.BigEndian.PutUint32(prefix, uint32(len(field)))
		result = append(result, prefix...)
		result = append(result, field...)
	}
	return result
}
func seal(aead cipher.AEAD, value string, associated []byte) ([]byte, []byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, unavailable()
	}
	return nonce, aead.Seal(nil, nonce, []byte(value), associated), nil
}
func open(aead cipher.AEAD, nonce, ciphertext, associated []byte) (string, error) {
	if len(nonce) != 12 || len(ciphertext) < 17 || len(ciphertext) > MaxValueBytes+16 {
		return "", unavailable()
	}
	plain, err := aead.Open(nil, nonce, ciphertext, associated)
	if err != nil {
		return "", unavailable()
	}
	value := string(plain)
	if !validValue(value) {
		return "", unavailable()
	}
	return value, nil
}
func validName(s string) bool {
	if len(s) < 1 || len(s) > 128 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
func validValue(s string) bool {
	return len(s) >= 1 && len(s) <= MaxValueBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func validDescription(s string) bool { return len(s) <= MaxDescriptionBytes && utf8.ValidString(s) }
