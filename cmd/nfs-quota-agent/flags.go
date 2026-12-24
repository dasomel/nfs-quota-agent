package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// parseFunc parses a subcommand's flags. It returns false when the caller only
// wanted the flag definitions, so the command must stop there.
type parseFunc func(*flag.FlagSet) bool

func parseArgs(args []string) parseFunc {
	return func(fs *flag.FlagSet) bool {
		// D1: the Usage functions print to stdout. After a bad flag that would
		// put text where a script expects output, so print it on stderr.
		usage := fs.Usage
		fs.Usage = func() {}
		fs.Init(fs.Name(), flag.ContinueOnError)
		switch err := fs.Parse(args); {
		case errors.Is(err, flag.ErrHelp):
			usage()
			os.Exit(0)
		case err != nil:
			os.Stdout = os.Stderr // the process ends here
			usage()
			os.Exit(2)
		}
		return true
	}
}

// enumValue is a string flag with a fixed set of values. Completion reads them
// from Choices, so the parser and the completion cannot disagree.
type enumValue struct {
	p       *string
	allowed []string
}

func enumVar(fs *flag.FlagSet, p *string, name, value, usage string, allowed ...string) {
	*p = value
	fs.Var(&enumValue{p, allowed}, name, usage)
}

func (e *enumValue) String() string {
	if e == nil || e.p == nil {
		return ""
	}
	return *e.p
}

func (e *enumValue) Set(s string) error {
	// The default is always accepted: --action="" means no filter.
	if s != *e.p && !slices.Contains(e.allowed, s) {
		return fmt.Errorf("accepted values: %s", strings.Join(e.allowed, ", "))
	}
	*e.p = s
	return nil
}

// Choices returns the accepted values.
func (e *enumValue) Choices() []string { return e.allowed }

// countValue is an int flag that rejects negative numbers.
type countValue struct{ p *int }

func countVar(fs *flag.FlagSet, p *int, name string, value int, usage string) {
	*p = value
	fs.Var(countValue{p}, name, usage)
}

func (c countValue) String() string {
	if c.p == nil {
		return "0"
	}
	return strconv.Itoa(*c.p)
}

func (c countValue) Set(s string) error {
	n, err := strconv.ParseInt(s, 0, strconv.IntSize)
	if err != nil || n < 0 {
		return errors.New("accepted values: whole numbers, 0 or more")
	}
	*c.p = int(n)
	return nil
}

// validateIntervals rejects intervals that would panic a ticker after startup.
//
// D2: only the intervals of enabled features are checked, so an unused flag
// stays as tolerant as before. A negative --orphan-grace-period or
// --history-retention stays accepted: the agent runs with them and the chart
// schema allows them.
func validateIntervals(sync time.Duration, autoCleanup bool, cleanup time.Duration,
	history bool, historyInterval time.Duration) error {
	for _, i := range []struct {
		flag  string
		value time.Duration
		used  bool
	}{
		{"--sync-interval", sync, true},
		{"--cleanup-interval", cleanup, autoCleanup},
		{"--history-interval", historyInterval, history},
	} {
		if i.used && i.value <= 0 {
			return fmt.Errorf("%s must be a positive duration such as 30s or 5m, got %s", i.flag, i.value)
		}
	}
	return nil
}
