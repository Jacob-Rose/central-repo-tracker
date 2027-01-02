// Package oldenv accepts the names environment variables had before the app
// was called Stray: RT_HOME for STRAY_HOME and so on. Service files, compose
// files and .env files from then still set them.
package oldenv

import (
	"os"
	"strings"
)

// Adopt sets STRAY_X from RT_X wherever STRAY_X is unset or empty (compose
// files pass an optional variable on as empty). Call it first thing in main.
func Adopt() {
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		name, ok := strings.CutPrefix(k, "RT_")
		if ok && v != "" && os.Getenv("STRAY_"+name) == "" {
			_ = os.Setenv("STRAY_"+name, v)
		}
	}
}
