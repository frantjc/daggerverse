package main

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestSlogConfig(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		level slog.Level
	}{
		{nil, slog.LevelInfo},
		{[]string{"--debug"}, slog.LevelDebug},
		{[]string{"-d"}, slog.LevelDebug},
		{[]string{"--debug=false"}, slog.LevelInfo},
		{[]string{"-q"}, slog.LevelError},
		{[]string{"-v"}, slog.LevelDebug},
		{[]string{"-q", "-v"}, slog.LevelWarn},
		{[]string{"-vv"}, slog.LevelDebug - 4},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var cfg slogConfig
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			cfg.addFlags(flags)
			require.NoError(t, flags.Parse(tc.args))
			require.Equal(t, tc.level, cfg.Level())
		})
	}
}
