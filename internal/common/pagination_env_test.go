package common

import "testing"

func TestMaxPageSizeFromEnv(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  int
	}{
		{"", 100},
		{"1000", 1000},
		{" 500 ", 500},
		{"50", 100},
		{"lots", 100},
	} {
		if got := maxPageSizeFromEnv(tt.value); got != tt.want {
			t.Errorf("maxPageSizeFromEnv(%q) = %d, want %d", tt.value, got, tt.want)
		}
	}
}
