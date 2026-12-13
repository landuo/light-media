package cookiecloud

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
)

// evpBytesToKey implements the OpenSSL/MD5 key derivation CryptoJS uses when
// AES is given a passphrase rather than a raw key.
func evpBytesToKey(passphrase, salt []byte, keyLen, ivLen int) ([]byte, []byte) {
	out := make([]byte, 0, keyLen+ivLen)
	var previous []byte
	data := append(append([]byte{}, passphrase...), salt...)
	for len(out) < keyLen+ivLen {
		hash := md5.New()
		hash.Write(previous)
		hash.Write(data)
		previous = hash.Sum(nil)
		out = append(out, previous...)
	}
	return out[:keyLen], out[keyLen : keyLen+ivLen]
}

// Decrypt decrypts a CryptoJS AES ciphertext in the "Salted__" format. The
// base64 cleanup mirrors Python's base64.b64decode(validate=False), which
// accepts stray non-alphabet characters and surplus padding.
func Decrypt(ciphertext, passphrase string) ([]byte, error) {
	filtered := make([]byte, 0, len(ciphertext))
	for index := 0; index < len(ciphertext); index++ {
		value := ciphertext[index]
		if value >= 'A' && value <= 'Z' || value >= 'a' && value <= 'z' ||
			value >= '0' && value <= '9' || value == '+' || value == '/' || value == '=' {
			filtered = append(filtered, value)
		}
	}
	for len(filtered) > 0 && filtered[len(filtered)-1] == '=' {
		padding := 0
		for index := len(filtered) - 1; index >= 0 && filtered[index] == '='; index-- {
			padding++
		}
		if padding <= 2 && len(filtered)%4 == 0 {
			break
		}
		filtered = filtered[:len(filtered)-1]
	}
	raw, err := base64.StdEncoding.DecodeString(string(filtered))
	if err != nil {
		return nil, fmt.Errorf("base64 解码失败: %w", err)
	}
	if len(raw) < 16 || !bytes.Equal(raw[:8], []byte("Salted__")) {
		return nil, errors.New("无效的 CryptoJS 密文格式")
	}
	salt := raw[8:16]
	key, iv := evpBytesToKey([]byte(passphrase), salt, 32, 16)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(raw[16:]) == 0 || len(raw[16:])%aes.BlockSize != 0 {
		return nil, errors.New("无效的 AES 密文长度")
	}
	decrypted := make([]byte, len(raw)-16)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(decrypted, raw[16:])
	padding := int(decrypted[len(decrypted)-1])
	// The original slices off the final byte without validating every PKCS#7
	// byte. Keep that tolerance; a zero or oversized padding returns empty.
	if padding == 0 || padding >= len(decrypted) {
		return []byte{}, nil
	}
	return decrypted[:len(decrypted)-padding], nil
}
