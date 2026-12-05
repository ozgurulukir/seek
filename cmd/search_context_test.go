package cmd

import "testing"

func TestClampContextRadius(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{-5, 0},
		{0, 0},
		{1, 1},
		{50, 50},
		{51, 50},
		{1 << 30, 50},
	}
	for _, tc := range cases {
		if got := clampContextRadius(tc.in); got != tc.want {
			t.Errorf("clampContextRadius(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestExpandContextClampPath(t *testing.T) {
	// expandContext applies the shared clamp before touching the store; a
	// hostile MCP client passing math.MaxInt must ride the same bounded path.
	// No results → nothing to expand, so a nil store is never dereferenced.
	expandContext(nil, 1<<30, nil)
}
