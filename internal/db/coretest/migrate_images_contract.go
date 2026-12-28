package coretest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// ErrorPut always returns an error.
func ErrorPut(_ string, _ []byte) (string, bool, error) {
	return "", false, errors.New("forced put failure")
}

// HexSHA256 computes the lowercase hex SHA-256 of b.
func HexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
