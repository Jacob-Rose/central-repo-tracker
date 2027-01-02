package oldenv

import (
	"os"
	"testing"
)

func TestAdopt(t *testing.T) {
	for k, v := range map[string]string{
		"RT_TEST_OLD": "old", "STRAY_TEST_OLD": "",
		"RT_TEST_BOTH": "old", "STRAY_TEST_BOTH": "new",
		"STRAY_TEST_NEW": "new",
		"RT_TEST_EMPTY":  "", "STRAY_TEST_EMPTY": "",
		"START_TEST": "x",
	} {
		t.Setenv(k, v)
	}
	Adopt()
	for k, want := range map[string]string{"OLD": "old", "BOTH": "new", "NEW": "new", "EMPTY": ""} {
		if got := os.Getenv("STRAY_TEST_" + k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}
