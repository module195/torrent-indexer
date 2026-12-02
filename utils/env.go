package utils

import (
	"os"
	"strconv"

	"github.com/module195/torrent-indexer/logging"
)

// EnvInt reads an integer env var. Unset keeps def; an invalid value keeps
// def with a warning instead of being ignored in silence.
func EnvInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		logging.Warn().Str("env", name).Str("value", v).Int("default", def).Msg("Invalid integer env var, using default")
		return def
	}
	return n
}
