package executor

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
)

const (
	deepSeekPowAlgorithm  = "DeepSeekHashV1"
	deepSeekPowMaxDiff    = 250000
	deepSeekPowMaxSaltLen = 1024
	deepSeekKeccakBlock   = 136 // SHA3-256 rate: (1600 - 2*256) / 8
	deepSeekKeccakRounds  = 23  // DeepSeekHashV1 skips round 0 (runs rounds 1..23)
)

var (
	deepSeekSHA3Pi   [24]int
	deepSeekSHA3Rotl [24]int
	deepSeekSHA3Iota [24]uint64
)

func init() {
	r := uint64(1)
	x, y := 1, 0
	for round := 0; round < 24; round++ {
		nx := y
		ny := (2*x + 3*y) % 5
		x, y = nx, ny
		deepSeekSHA3Pi[round] = 5*y + x
		deepSeekSHA3Rotl[round] = (((round + 1) * (round + 2)) / 2) % 64
		var t uint64
		for j := 0; j < 7; j++ {
			r = ((r << 1) ^ ((r >> 7) * 0x71)) & 0xff
			if r&2 != 0 {
				t ^= 1 << ((1 << j) - 1)
			}
		}
		deepSeekSHA3Iota[round] = t
	}
}

func deepSeekKeccakP23(s *[25]uint64) {
	var b [5]uint64
	for round := 24 - deepSeekKeccakRounds; round < 24; round++ {
		for x := 0; x < 5; x++ {
			b[x] = s[x] ^ s[x+5] ^ s[x+10] ^ s[x+15] ^ s[x+20]
		}
		for x := 0; x < 5; x++ {
			t := bits.RotateLeft64(b[(x+1)%5], 1) ^ b[(x+4)%5]
			for y := 0; y < 25; y += 5 {
				s[x+y] ^= t
			}
		}
		cur := s[1]
		for t := 0; t < 24; t++ {
			shift := deepSeekSHA3Rotl[t]
			pi := deepSeekSHA3Pi[t]
			next := s[pi]
			s[pi] = bits.RotateLeft64(cur, shift)
			cur = next
		}
		for y := 0; y < 25; y += 5 {
			b0, b1, b2, b3, b4 := s[y], s[y+1], s[y+2], s[y+3], s[y+4]
			s[y] = b0 ^ (^b1 & b2)
			s[y+1] = b1 ^ (^b2 & b3)
			s[y+2] = b2 ^ (^b3 & b4)
			s[y+3] = b3 ^ (^b4 & b0)
			s[y+4] = b4 ^ (^b0 & b1)
		}
		s[0] ^= deepSeekSHA3Iota[round]
	}
}

func deepSeekHash23(input []byte) [32]byte {
	var stateBytes [200]byte
	var lanes [25]uint64
	pos := 0
	for _, b := range input {
		stateBytes[pos] ^= b
		pos++
		if pos == deepSeekKeccakBlock {
			for i := 0; i < 25; i++ {
				lanes[i] = binary.LittleEndian.Uint64(stateBytes[i*8 : i*8+8])
			}
			deepSeekKeccakP23(&lanes)
			for i := 0; i < 25; i++ {
				binary.LittleEndian.PutUint64(stateBytes[i*8:i*8+8], lanes[i])
			}
			pos = 0
		}
	}
	stateBytes[pos] ^= 0x06
	stateBytes[deepSeekKeccakBlock-1] ^= 0x80
	for i := 0; i < 25; i++ {
		lanes[i] = binary.LittleEndian.Uint64(stateBytes[i*8 : i*8+8])
	}
	deepSeekKeccakP23(&lanes)
	for i := 0; i < 4; i++ {
		binary.LittleEndian.PutUint64(stateBytes[i*8:i*8+8], lanes[i])
	}
	var out [32]byte
	copy(out[:], stateBytes[:32])
	return out
}

// deepSeekPowChallenge models the JSON payload returned by /api/v0/chat/create_pow_challenge.
type deepSeekPowChallenge struct {
	Algorithm  string `json:"algorithm"`
	Challenge  string `json:"challenge"`
	Salt       string `json:"salt"`
	Difficulty int    `json:"difficulty"`
	ExpireAt   int64  `json:"expire_at"`
	Signature  string `json:"signature"`
	TargetPath string `json:"target_path"`
}

func validateDeepSeekPowChallenge(ch deepSeekPowChallenge) (prefix string, target [32]byte, err error) {
	if ch.Algorithm != deepSeekPowAlgorithm {
		return "", target, fmt.Errorf("unsupported DeepSeek PoW algorithm: %s", ch.Algorithm)
	}
	if len(ch.Challenge) != 64 {
		return "", target, errors.New("DeepSeek PoW challenge must be 64 hex characters")
	}
	decoded, errHex := hex.DecodeString(ch.Challenge)
	if errHex != nil || len(decoded) != 32 {
		return "", target, errors.New("DeepSeek PoW challenge must be valid SHA3-256 hex")
	}
	copy(target[:], decoded)
	if ch.Salt == "" || len(ch.Salt) > deepSeekPowMaxSaltLen {
		return "", target, fmt.Errorf("DeepSeek PoW salt length must be 1..%d", deepSeekPowMaxSaltLen)
	}
	if ch.Difficulty < 1 || ch.Difficulty > deepSeekPowMaxDiff {
		return "", target, fmt.Errorf("DeepSeek PoW difficulty must be 1..%d", deepSeekPowMaxDiff)
	}
	if ch.ExpireAt < 0 {
		return "", target, errors.New("DeepSeek PoW expire_at must be non-negative")
	}
	return ch.Salt + "_" + strconv.FormatInt(ch.ExpireAt, 10) + "_", target, nil
}

// FindDeepSeekPowNonce brute-forces the DeepSeekHashV1 nonce within [0, difficulty).
func FindDeepSeekPowNonce(ctx context.Context, prefix string, target [32]byte, difficulty int) (int, error) {
	var snapBytes [200]byte
	var lanes [25]uint64
	pos := 0
	for i := 0; i < len(prefix); i++ {
		snapBytes[pos] ^= prefix[i]
		pos++
		if pos == deepSeekKeccakBlock {
			for k := 0; k < 25; k++ {
				lanes[k] = binary.LittleEndian.Uint64(snapBytes[k*8 : k*8+8])
			}
			deepSeekKeccakP23(&lanes)
			for k := 0; k < 25; k++ {
				binary.LittleEndian.PutUint64(snapBytes[k*8:k*8+8], lanes[k])
			}
			pos = 0
		}
	}

	var nonceBuf [24]byte
	var workBytes [200]byte
	var workLanes [25]uint64
	var digest [32]byte

	for nonce := 0; nonce < difficulty; nonce++ {
		if nonce&0x3ff == 0 && ctx != nil {
			if err := ctx.Err(); err != nil {
				return -1, err
			}
		}
		workBytes = snapBytes
		p := pos
		nb := strconv.AppendInt(nonceBuf[:0], int64(nonce), 10)
		for _, ch := range nb {
			workBytes[p] ^= ch
			p++
			if p == deepSeekKeccakBlock {
				for k := 0; k < 25; k++ {
					workLanes[k] = binary.LittleEndian.Uint64(workBytes[k*8 : k*8+8])
				}
				deepSeekKeccakP23(&workLanes)
				for k := 0; k < 25; k++ {
					binary.LittleEndian.PutUint64(workBytes[k*8:k*8+8], workLanes[k])
				}
				p = 0
			}
		}
		workBytes[p] ^= 0x06
		workBytes[deepSeekKeccakBlock-1] ^= 0x80
		for k := 0; k < 25; k++ {
			workLanes[k] = binary.LittleEndian.Uint64(workBytes[k*8 : k*8+8])
		}
		deepSeekKeccakP23(&workLanes)
		for k := 0; k < 4; k++ {
			binary.LittleEndian.PutUint64(digest[k*8:k*8+8], workLanes[k])
		}
		if digest == target {
			return nonce, nil
		}
	}
	return -1, errors.New("DeepSeek PoW nonce not found within difficulty limit")
}

// SolveDeepSeekPow solves a DeepSeekHashV1 challenge and returns the base64-encoded X-Ds-Pow-Response header value.
func SolveDeepSeekPow(ctx context.Context, ch deepSeekPowChallenge) (string, error) {
	prefix, target, err := validateDeepSeekPowChallenge(ch)
	if err != nil {
		return "", err
	}
	answer, err := FindDeepSeekPowNonce(ctx, prefix, target, ch.Difficulty)
	if err != nil {
		return "", err
	}
	payload := struct {
		Algorithm  string `json:"algorithm"`
		Challenge  string `json:"challenge"`
		Salt       string `json:"salt"`
		Answer     int    `json:"answer"`
		Signature  string `json:"signature"`
		TargetPath string `json:"target_path"`
	}{
		Algorithm:  ch.Algorithm,
		Challenge:  strings.ToLower(ch.Challenge),
		Salt:       ch.Salt,
		Answer:     answer,
		Signature:  ch.Signature,
		TargetPath: ch.TargetPath,
	}
	raw, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return "", errMarshal
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}
