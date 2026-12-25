package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/completion"
)

// command is one subcommand. The dispatcher and shell completion both read
// this list, so a subcommand or flag cannot be in one and not the other.
type command struct {
	name    string
	summary string
	flags   func(parseFunc) // defines the flags, parses, runs; nil without flags
	plain   func([]string)  // used when flags is nil
	args    []string        // accepted positional arguments, for completion
}

func commands() []command {
	list := []command{
		{name: "run", summary: "Run the quota enforcement agent", flags: runAgent},
		{name: "status", summary: "Show quota status and disk usage", flags: statusCmd},
		{name: "top", summary: "Show top directories by usage", flags: topCmd},
		{name: "report", summary: "Generate quota report", flags: runReport},
		{name: "cleanup", summary: "Remove orphaned quotas", flags: runCleanup},
		{name: "ui", summary: "Start web UI dashboard", flags: runUI},
		{name: "audit", summary: "Query audit logs", flags: auditCmd},
		{name: "doctor", summary: "Check that this host can enforce quotas (read-only)", flags: doctorCmd},
		{name: "completion", summary: "Generate shell completion script", args: completion.Shells,
			plain: func(args []string) { completion.RunCompletion(args, completionCommands()) }},
		{name: "version", summary: "Print version information",
			plain: func([]string) { fmt.Printf("nfs-quota-agent version %s\n", version) }},
		{name: "help", summary: "Show help", plain: helpCommand},
	}
	// help takes the name of any command, itself included.
	help := &list[len(list)-1]
	for _, c := range list {
		help.args = append(help.args, c.name)
	}
	return list
}

// helpCommand prints what `<command> --help` prints for the first argument that
// names a command, and the general help without one.
func helpCommand(args []string) {
	i := slices.IndexFunc(args, func(a string) bool { return a != "" && !strings.HasPrefix(a, "-") })
	switch {
	case i < 0 || args[i] == "help":
		printUsage()
	case args[i] == "completion": // no --help; without a shell it prints its usage
		completion.RunCompletion(nil, nil)
	default:
		dispatch(args[i], []string{"--help"})
	}
}

func completionCommands() []completion.Command {
	var out []completion.Command
	for _, c := range commands() {
		cc := completion.Command{Name: c.name, Summary: c.summary, Args: c.args}
		if c.flags != nil {
			c.flags(func(fs *flag.FlagSet) bool {
				cc.Flags = fs
				return false
			})
		}
		out = append(out, cc)
	}
	return out
}

// rejectExtraArguments refuses the arguments a command without flags would
// ignore: all of them, or all after the one it takes (completion's shell, help's
// command).
func rejectExtraArguments(c command, args []string) {
	taken := 0
	if c.args != nil {
		taken = 1
	}
	for i, a := range args {
		if i >= taken && !strings.HasPrefix(a, "-") {
			rejectArgument(c.name, a, "")
		}
	}
}

func dispatch(name string, args []string) {
	switch name {
	case "--version", "-v":
		name = "version"
	case "--help", "-h":
		name = "help"
	}
	for _, c := range commands() {
		if c.name != name {
			continue
		}
		if c.flags != nil {
			c.flags(parseArgs(args))
		} else {
			rejectExtraArguments(c, args)
			c.plain(args)
		}
		return
	}
	// If not a known command, assume it's a flag for 'run'
	if name != "" && name[0] == '-' {
		runAgent(parseArgs(append([]string{name}, args...)))
		return
	}
	fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", name)
	printUsage()
	os.Exit(1)
}
