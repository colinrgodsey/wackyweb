package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	aes128GCMRecordSize = 4096
	maxPushPayloadBytes = 3800
	aes128GCMHeaderLen  = 16 + 4 + 1 + 65 // salt(16) + rs(4) + idlen(1) + keyid(65)
)

// EncryptAES128GCM encrypts payload for a Web Push subscription using RFC 8291
// (aes128gcm content coding) and RFC 8188 single-record framing.
func EncryptAES128GCM(payload, uaPublicKey, authSecret []byte) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}
	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ephemeral P-256 key: %w", err)
	}
	return encryptAES128GCMWith(payload, uaPublicKey, authSecret, salt, asPriv, aes128GCMRecordSize)
}

func encryptAES128GCMWith(payload, uaPublicKey, authSecret, salt []byte, asPriv *ecdh.PrivateKey, recordSize uint32) ([]byte, error) {
	if len(payload) > maxPushPayloadBytes {
		return nil, fmt.Errorf("push payload too large (%d bytes, max %d)", len(payload), maxPushPayloadBytes)
	}
	if len(uaPublicKey) != 65 || uaPublicKey[0] != 0x04 {
		return nil, errors.New("subscriber p256dh key must be a 65-byte uncompressed P-256 point")
	}
	if len(authSecret) != 16 {
		return nil, errors.New("subscriber auth secret must be 16 bytes")
	}
	if len(salt) != 16 {
		return nil, errors.New("salt must be 16 bytes")
	}

	uaPub, err := ecdh.P256().NewPublicKey(uaPublicKey)
	if err != nil {
		return nil, fmt.Errorf("invalid subscriber p256dh key: %w", err)
	}
	asPubBytes := asPriv.PublicKey().Bytes()

	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh key agreement: %w", err)
	}

	cek, nonce, err := deriveWebPushKeyNonce(ecdhSecret, authSecret, uaPublicKey, asPubBytes, salt)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	// RFC 8188 final record delimiter byte 0x02 with zero trailing padding.
	record := make([]byte, len(payload)+1)
	copy(record, payload)
	record[len(payload)] = 0x02

	ciphertext := gcm.Seal(nil, nonce, record, nil)

	out := make([]byte, 0, aes128GCMHeaderLen+len(ciphertext))
	out = append(out, salt...)
	var rsBuf [4]byte
	binary.BigEndian.PutUint32(rsBuf[:], recordSize)
	out = append(out, rsBuf[:]...)
	out = append(out, byte(len(asPubBytes)))
	out = append(out, asPubBytes...)
	out = append(out, ciphertext...)
	return out, nil
}

// DecryptAES128GCM decrypts an RFC 8291 aes128gcm message given the subscriber's
// private P-256 key and 16-byte auth secret. Used to verify encryption round-trips.
func DecryptAES128GCM(body []byte, uaPriv *ecdh.PrivateKey, authSecret []byte) ([]byte, error) {
	if len(body) < aes128GCMHeaderLen+17 {
		return nil, errors.New("aes128gcm body too short")
	}
	salt := body[:16]
	idLen := int(body[20])
	if idLen != 65 || len(body) < 21+idLen+17 {
		return nil, errors.New("unexpected aes128gcm keyid length")
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		return nil, fmt.Errorf("invalid sender public key: %w", err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh: %w", err)
	}
	uaPubBytes := uaPriv.PublicKey().Bytes()

	cek, nonce, err := deriveWebPushKeyNonce(ecdhSecret, authSecret, uaPubBytes, asPubBytes, salt)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plainRecord, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("aes-gcm open: %w", err)
	}
	// Strip trailing 0x00 padding bytes and final 0x02 delimiter per RFC 8188.
	end := len(plainRecord) - 1
	for end >= 0 && plainRecord[end] == 0x00 {
		end--
	}
	if end < 0 || plainRecord[end] != 0x02 {
		return nil, errors.New("missing RFC 8188 final record delimiter")
	}
	return plainRecord[:end], nil
}

func deriveWebPushKeyNonce(ecdhSecret, authSecret, uaPubBytes, asPubBytes, salt []byte) (cek, nonce []byte, err error) {
	// RFC 8291 Section 3.3:
	// PRK_key = HMAC-SHA-256(auth_secret, ecdh_secret)
	// key_info = "WebPush: info" || 0x00 || ua_public || as_public
	// IKM = HKDF-Expand(PRK_key, key_info, 32)
	prkKey, err := hkdf.Extract(sha256.New, ecdhSecret, authSecret)
	if err != nil {
		return nil, nil, err
	}
	keyInfo := make([]byte, 0, len("WebPush: info\x00")+len(uaPubBytes)+len(asPubBytes))
	keyInfo = append(keyInfo, "WebPush: info\x00"...)
	keyInfo = append(keyInfo, uaPubBytes...)
	keyInfo = append(keyInfo, asPubBytes...)

	ikm, err := hkdf.Expand(sha256.New, prkKey, string(keyInfo), 32)
	if err != nil {
		return nil, nil, err
	}

	// RFC 8291 Section 3.4:
	// PRK = HMAC-SHA-256(salt, IKM)
	// CEK = HKDF-Expand(PRK, "Content-Encoding: aes128gcm\x00", 16)
	// NONCE = HKDF-Expand(PRK, "Content-Encoding: nonce\x00", 12)
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, nil, err
	}
	cek, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, nil, err
	}
	nonce, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, nil, err
	}
	return cek, nonce, nil
}
