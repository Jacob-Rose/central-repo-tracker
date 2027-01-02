package server

import (
	"os"
	"testing"

	"github.com/Jacob-Rose/stray/internal/fixtures"
)

func TestMain(m *testing.M) {
	fixtures.IsolateProcess()
	os.Exit(m.Run())
}
