package middleware

import (
	"os"

	"github.com/rs/zerolog"
)

// testLogger returns a zerolog logger that writes to os.Stderr for tests.
func testLogger() zerolog.Logger {
	return zerolog.New(os.Stderr).With().Timestamp().Logger()
}
