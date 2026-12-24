package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var brightnessRe = regexp.MustCompile(`^[+-]?\d+(\.\d)?%?$`)

// parseBrightness reads "40", "+10" or "-12.5". level is in tenths of a
// percent; a leading sign makes it a relative step, negative meaning down.
func parseBrightness(s string) (level int, relative bool, err error) {
	bad := fmt.Errorf("brightness must be 0-100, +N or -N with at most one decimal, got %q", s)
	if !brightnessRe.MatchString(s) {
		return 0, false, bad
	}
	v, err := strconv.ParseFloat(strings.TrimSuffix(s, "%"), 64)
	if err != nil {
		return 0, false, bad
	}
	relative = s[0] == '+' || s[0] == '-'
	if !relative && v > 100 {
		return 0, false, bad
	}
	return int(math.Round(max(-100, min(100, v)) * 10)), relative, nil
}
