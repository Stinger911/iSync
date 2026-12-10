// Package hashcash implements Apple's X-Apple-HC proof-of-work header used
// by idmsa.apple.com web sign-in. It mirrors the Hashcash-like algorithm
// observed in current pyicloud / fastlane / rclone SRP flows.
package hashcash

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Solve finds a counter such that SHA256(challenge + counter) has at least
// `bits` leading zero bits. The returned string is the value for the
// X-Apple-HC header, formatted as: "1:<bits>:<challenge>::<counter>".
// If challenge already contains colons (some Apple challenges are already
// formatted), it is used as-is for the SHA input.
func Solve(bits int, challenge string) string {
	if bits <= 0 {
		return fmt.Sprintf("1:10:%s::0", challenge)
	}
	prefix := strings.TrimSuffix(challenge, ":")
	for counter := uint64(0); ; counter++ {
		test := prefix + ":" + strconv.FormatUint(counter, 10)
		sum := sha256.Sum256([]byte(test))
		if leadingZeroBits(sum[:]) >= bits {
			return fmt.Sprintf("1:%d:%s::%d", bits, challenge, counter)
		}
	}
}

func leadingZeroBits(b []byte) int {
	count := 0
	for _, v := range b {
		for i := 7; i >= 0; i-- {
			if v&(1<<i) != 0 {
				return count
			}
			count++
		}
	}
	return count
}

// SolveForHeader parses a previous X-Apple-Hc-Challenge and X-Apple-Hc-Bits
// response header pair and returns the X-Apple-HC value to send back.
func SolveForHeader(bits, challenge string) (string, error) {
	b, err := strconv.Atoi(bits)
	if err != nil {
		return "", fmt.Errorf("hashcash: invalid bits %q: %w", bits, err)
	}
	return Solve(b, challenge), nil
}

// Validate checks whether token is a plausible X-Apple-HC value and its
// SHA256 has the claimed number of leading zero bits. It is mainly useful
// in tests.
func Validate(token string) bool {
	parts := strings.Split(token, ":")
	if len(parts) != 5 {
		return false
	}
	if parts[0] != "1" {
		return false
	}
	bits, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	challenge := strings.TrimSuffix(parts[2], ":")
	counter := parts[4]
	test := challenge + ":" + counter
	sum := sha256.Sum256([]byte(test))
	return leadingZeroBits(sum[:]) >= bits
}

// ChallengeInfo is a convenience struct returned by ParseResponse.
type ChallengeInfo struct {
	Bits      int
	Challenge string
}

// ParseResponse extracts the Hashcash challenge from response headers.
func ParseResponse(bitsHdr, challengeHdr string) (ChallengeInfo, error) {
	if bitsHdr == "" || challengeHdr == "" {
		return ChallengeInfo{}, fmt.Errorf("hashcash: missing Hashcash headers")
	}
	bits, err := strconv.Atoi(bitsHdr)
	if err != nil {
		return ChallengeInfo{}, fmt.Errorf("hashcash: invalid bits header %q: %w", bitsHdr, err)
	}
	return ChallengeInfo{Bits: bits, Challenge: challengeHdr}, nil
}

// EncodeHex is a small helper for hex encoding; not used by the solver but
// kept for parity with some reference implementations.
func EncodeHex(b []byte) string { return hex.EncodeToString(b) }
