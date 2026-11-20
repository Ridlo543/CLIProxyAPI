package executor

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestDeepSeekHash23Vectors(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "short",
			input: "salt123_1700000000_42",
			want:  "8b75493af18a0ece542541e2e9f30ca73b5411d8610d448acee6144768c92a08",
		},
		{
			name:  "multiblock",
			input: strings.Repeat("x", 140) + "_1700000000_7",
			want:  "95c52736d162e51f1e189908d4be1c86e3e3b2c3e6d0451b216436c998bce9f0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deepSeekHash23([]byte(tc.input))
			gotHex := hex.EncodeToString(got[:])
			if gotHex != tc.want {
				t.Fatalf("deepSeekHash23(%q) = %s, want %s", tc.input, gotHex, tc.want)
			}
		})
	}
}

func TestSolveDeepSeekPow(t *testing.T) {
	ch := deepSeekPowChallenge{
		Algorithm:  deepSeekPowAlgorithm,
		Challenge:  "8b75493af18a0ece542541e2e9f30ca73b5411d8610d448acee6144768c92a08",
		Salt:       "salt123",
		Difficulty: 100,
		ExpireAt:   1700000000,
		Signature:  "sig-abc",
		TargetPath: "/api/v0/chat/completion",
	}
	encoded, err := SolveDeepSeekPow(context.Background(), ch)
	if err != nil {
		t.Fatalf("SolveDeepSeekPow() error = %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64 decode error = %v", err)
	}
	var decoded struct {
		Answer int    `json:"answer"`
		Salt   string `json:"salt"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json unmarshal error = %v", err)
	}
	if decoded.Answer != 42 {
		t.Fatalf("answer = %d, want 42", decoded.Answer)
	}
	if decoded.Salt != "salt123" {
		t.Fatalf("salt = %q, want salt123", decoded.Salt)
	}
}

func TestSolveDeepSeekPowMultiblock(t *testing.T) {
	ch := deepSeekPowChallenge{
		Algorithm:  deepSeekPowAlgorithm,
		Challenge:  "95c52736d162e51f1e189908d4be1c86e3e3b2c3e6d0451b216436c998bce9f0",
		Salt:       strings.Repeat("x", 140),
		Difficulty: 50,
		ExpireAt:   1700000000,
		Signature:  "sig-multi",
		TargetPath: "/api/v0/chat/completion",
	}
	encoded, err := SolveDeepSeekPow(context.Background(), ch)
	if err != nil {
		t.Fatalf("SolveDeepSeekPow() error = %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64 decode error = %v", err)
	}
	var decoded struct {
		Answer int `json:"answer"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json unmarshal error = %v", err)
	}
	if decoded.Answer != 7 {
		t.Fatalf("answer = %d, want 7", decoded.Answer)
	}
}
