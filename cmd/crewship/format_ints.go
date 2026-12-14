package main

import (
	"strconv"
	"strings"
)

// joinInts renders migration versions as a comma-separated list.
func joinInts(v []int) string {
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}
