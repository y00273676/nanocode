package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	fernetVersion       = byte(0x80)
	fernetSigningKeyLen = 16
	fernetEncryptionLen = 16
	fernetKeyLen        = fernetSigningKeyLen + fernetEncryptionLen
	fernetTimestampLen  = 8
	fernetIVLen         = aes.BlockSize
	fernetHMACLen       = sha256.Size
	fernetMinimumLen    = 1 + fernetTimestampLen + fernetIVLen + aes.BlockSize + fernetHMACLen
)

var (
	ErrInvalidFernetKey        = errors.New("NANOCODE_SESSION_ENCRYPTION_KEY is invalid")
	ErrFernetAuthentication    = errors.New("encrypted session authentication failed")
	errInvalidFernetPayloadUTF = errors.New("encrypted session payload must be valid UTF-8")
)

// FernetSessionCodec 实现 cryptography.fernet 兼容的 AES-128-CBC + HMAC-SHA256 token。
type FernetSessionCodec struct {
	signingKey    [fernetSigningKeyLen]byte
	encryptionKey [fernetEncryptionLen]byte
	clock         func() time.Time
	random        io.Reader
}

// NewFernetSessionCodec 从 URL-safe base64 Fernet key 创建认证加密 codec。
func NewFernetSessionCodec(key string) (*FernetSessionCodec, error) {
	return newFernetSessionCodec(key, time.Now, rand.Reader)
}

func newFernetSessionCodec(key string, clock func() time.Time, random io.Reader) (*FernetSessionCodec, error) {
	decoded, err := base64.URLEncoding.DecodeString(key)
	if err != nil || len(decoded) != fernetKeyLen {
		return nil, ErrInvalidFernetKey
	}
	if clock == nil {
		clock = time.Now
	}
	if random == nil {
		random = rand.Reader
	}
	codec := &FernetSessionCodec{clock: clock, random: random}
	copy(codec.signingKey[:], decoded[:fernetSigningKeyLen])
	copy(codec.encryptionKey[:], decoded[fernetSigningKeyLen:])
	return codec, nil
}

// Encode 生成带当前 Unix 秒时间戳和随机 IV 的 Fernet token。
func (codec *FernetSessionCodec) Encode(payload string) (string, error) {
	if codec == nil || !utf8.ValidString(payload) {
		return "", errInvalidFernetPayloadUTF
	}
	unixSeconds := codec.clock().Unix()
	if unixSeconds < 0 {
		return "", fmt.Errorf("Fernet timestamp predates Unix epoch")
	}
	iv := make([]byte, fernetIVLen)
	if _, err := io.ReadFull(codec.random, iv); err != nil {
		return "", fmt.Errorf("generating Fernet IV: %w", err)
	}
	block, err := aes.NewCipher(codec.encryptionKey[:])
	if err != nil {
		return "", err
	}
	padded := fernetPKCS7Pad([]byte(payload), aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	token := make([]byte, 1+fernetTimestampLen+fernetIVLen+len(ciphertext)+fernetHMACLen)
	token[0] = fernetVersion
	binary.BigEndian.PutUint64(token[1:1+fernetTimestampLen], uint64(unixSeconds))
	copy(token[1+fernetTimestampLen:], iv)
	ciphertextOffset := 1 + fernetTimestampLen + fernetIVLen
	copy(token[ciphertextOffset:], ciphertext)
	mac := hmac.New(sha256.New, codec.signingKey[:])
	_, _ = mac.Write(token[:len(token)-fernetHMACLen])
	copy(token[len(token)-fernetHMACLen:], mac.Sum(nil))
	return base64.URLEncoding.EncodeToString(token), nil
}

// Decode 先以常量时间验证 HMAC，再执行 AES-CBC 解密与严格 PKCS7 去填充。
func (codec *FernetSessionCodec) Decode(payload string) (string, error) {
	if codec == nil {
		return "", ErrFernetAuthentication
	}
	token, err := base64.URLEncoding.DecodeString(strings.TrimSpace(payload))
	if err != nil || len(token) < fernetMinimumLen || token[0] != fernetVersion {
		return "", ErrFernetAuthentication
	}
	messageEnd := len(token) - fernetHMACLen
	mac := hmac.New(sha256.New, codec.signingKey[:])
	_, _ = mac.Write(token[:messageEnd])
	if !hmac.Equal(mac.Sum(nil), token[messageEnd:]) {
		return "", ErrFernetAuthentication
	}
	ciphertextOffset := 1 + fernetTimestampLen + fernetIVLen
	ciphertext := token[ciphertextOffset:messageEnd]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return "", ErrFernetAuthentication
	}
	block, err := aes.NewCipher(codec.encryptionKey[:])
	if err != nil {
		return "", ErrFernetAuthentication
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, token[1+fernetTimestampLen:ciphertextOffset]).CryptBlocks(plaintext, ciphertext)
	plaintext, ok := fernetPKCS7Unpad(plaintext, aes.BlockSize)
	if !ok || !utf8.Valid(plaintext) {
		return "", ErrFernetAuthentication
	}
	return string(plaintext), nil
}

func fernetPKCS7Pad(plaintext []byte, blockSize int) []byte {
	padding := blockSize - len(plaintext)%blockSize
	result := make([]byte, len(plaintext)+padding)
	copy(result, plaintext)
	for index := len(plaintext); index < len(result); index++ {
		result[index] = byte(padding)
	}
	return result
}

func fernetPKCS7Unpad(plaintext []byte, blockSize int) ([]byte, bool) {
	if len(plaintext) == 0 || len(plaintext)%blockSize != 0 {
		return nil, false
	}
	padding := int(plaintext[len(plaintext)-1])
	if padding < 1 || padding > blockSize || padding > len(plaintext) {
		return nil, false
	}
	for _, value := range plaintext[len(plaintext)-padding:] {
		if int(value) != padding {
			return nil, false
		}
	}
	return plaintext[:len(plaintext)-padding], true
}
