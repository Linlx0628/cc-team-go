package version

import "testing"

func TestStringIsNotEmpty(t *testing.T) {
	if got := String(); got == "" {
		t.Fatal("version string must not be empty")
	}
}
