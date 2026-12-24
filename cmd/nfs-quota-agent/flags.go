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
		if fs.NArg() > 0 {
			rejectArgument(fs.Name(), fs.Arg(0), booleanBefore(fs, args[:len(args)-fs.NArg()]))
		}
		return true
	}
}

// rejectArgument ends the process: flag stops at the first argument that is not
// a flag, so running on would drop it and every flag after it.
func rejectArgument(command, arg, boolFlag string) {
	fmt.Fprintf(os.Stderr, "Error: %s: unexpected argument %q\n", command, arg)
	if boolFlag != "" {
		fmt.Fprintf(os.Stderr, "--%[1]s is a boolean flag: write --%[1]s=true or --%[1]s=false\n", boolFlag)
	}
	fmt.Fprintf(os.Stderr, "Run 'nfs-quota-agent %s --help' for usage.\n", command)
	os.Exit(2)
}

// booleanBefore returns the name of the boolean flag that ends parsed, written
// without a value, or "".
func booleanBefore(fs *flag.FlagSet, parsed []string) string {
	if len(parsed) == 0 || !strings.HasPrefix(parsed[len(parsed)-1], "-") {
		return ""
	}
	name := strings.TrimLeft(parsed[len(parsed)-1], "-")
	if f := fs.Lookup(name); f != nil {
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			return name
		}
	}
	return ""
}

// enumValue is a string flag with a fixed set of values. Completion reads them
// from Choices, so the parser and the completion cannot disagree.
type enumValue struct {
	p       *string
	allowed []string
	// empty: "" is accepted and passed on, where the command already gave an
	// empty value a meaning before values were checked (audit --action: no
	// filter; audit --format: text; report --format: table).
	empty bool
}

func enumVar(fs *flag.FlagSet, p *string, name, value, usage string, allowed ...string) *enumValue {
	*p = value
	e := &enumValue{p: p, allowed: allowed}
	fs.Var(e, name, usage)
	return e
}

func (e *enumValue) String() string {
	if e == nil || e.p == nil {
		return ""
	}
	return *e.p
}

func (e *enumValue) Set(s string) error {
	if (s != "" || !e.empty) && !slices.Contains(e.allowed, s) {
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
