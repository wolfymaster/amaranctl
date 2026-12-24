package main

import (
	"encoding/hex"
	"testing"
)

func TestTelinkBrightness(t *testing.T) {
	for level, want := range map[int]string{
		0: "8f00000000000000008f", 10: "1100000000000080028f", 500: "0c000000000000007d8f",
		750: "ca00000000000080bb8f", 1000: "8900000000000000fa8f",
	} {
		if got := hex.EncodeToString(telinkBrightness(level)); got != want {
			t.Errorf("%d: %s, want %s", level, got, want)
		}
	}
}

func TestParseBrightness(t *testing.T) {
	for in, want := range map[string]struct {
		level    int
		relative bool
	}{
		"40": {400, false}, "40%": {400, false}, "0": {0, false}, "100": {1000, false},
		"12.5": {125, false}, "+10": {100, true}, "-10": {-100, true},
		"+0.1": {1, true}, "+250": {1000, true}, "-250": {-1000, true},
	} {
		level, relative, err := parseBrightness(in)
		if err != nil || level != want.level || relative != want.relative {
			t.Errorf("%q: %d %v %v", in, level, relative, err)
		}
	}
	for _, in := range []string{"", "c300d", "101", "100.1", "12.55", "1e2", "NaN", "+", "++5", ".5", "%"} {
		if _, _, err := parseBrightness(in); err == nil {
			t.Errorf("%q: want error", in)
		}
	}
}
