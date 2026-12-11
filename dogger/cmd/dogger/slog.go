package main

import (
	"fmt"
	"log/slog"
	"strconv"

	"github.com/spf13/pflag"
)

// slogConfig is a slog.Leveler set by the --debug, --quiet and --verbose
// flags. It is at info until a flag says otherwise.
type slogConfig struct {
	level slog.Level
}

var _ slog.Leveler = new(slogConfig)

// Level implements slog.Leveler.
func (s *slogConfig) Level() slog.Level {
	return s.level
}

func (s *slogConfig) addFlags(flags *pflag.FlagSet) {
	flags.AddFlag(&pflag.Flag{
		Name:        "debug",
		Shorthand:   "d",
		Value:       &levelIfSet{level: &s.level, ifSet: slog.LevelDebug},
		NoOptDefVal: "true",
		Usage:       "print debug logs, e.g. every request",
	})
	flags.AddFlag(&pflag.Flag{
		Name:        "quiet",
		Shorthand:   "q",
		Value:       &levelIfSet{level: &s.level, ifSet: slog.LevelError},
		NoOptDefVal: "true",
		Usage:       "only print errors",
	})
	flags.AddFlag(&pflag.Flag{
		Name:        "verbose",
		Shorthand:   "v",
		Value:       &levelCount{level: &s.level, increment: slog.LevelWarn - slog.LevelError},
		NoOptDefVal: "+1",
		Usage:       "more verbose logging (repeatable)",
	})
}

// levelIfSet sets a level when its flag is true.
type levelIfSet struct {
	level *slog.Level
	ifSet slog.Level
}

var _ pflag.Value = new(levelIfSet)

// Set implements pflag.Value.
func (b *levelIfSet) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	if v {
		*b.level = b.ifSet
	}
	return nil
}

// String implements pflag.Value.
func (b *levelIfSet) String() string {
	return fmt.Sprint(*b.level == b.ifSet)
}

// Type implements pflag.Value.
func (b *levelIfSet) Type() string {
	return "bool"
}

// IsBoolFlag implements pflag's boolFlag.
func (b *levelIfSet) IsBoolFlag() bool {
	return true
}

// levelCount moves a level by increment each time its flag is given.
type levelCount struct {
	level     *slog.Level
	increment slog.Level
}

var _ pflag.Value = new(levelCount)

// Set implements pflag.Value.
func (c *levelCount) Set(s string) error {
	v, err := strconv.ParseInt(s, 0, 0)
	if err != nil {
		return err
	}
	*c.level += slog.Level(v) * c.increment
	return nil
}

// String implements pflag.Value.
func (c *levelCount) String() string {
	return c.level.String()
}

// Type implements pflag.Value.
func (c *levelCount) Type() string {
	return "count"
}
