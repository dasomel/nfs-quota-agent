package main

import (
	"flag"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/completion"
)

func script(t *testing.T, shell string) string {
	t.Helper()
	return capture(t, &os.Stdout, func() { dispatch("completion", []string{shell}) })
}

// The golden files show a reviewer what a new or changed flag does to the
// scripts: go test ./cmd/nfs-quota-agent -run Golden -update
func TestCompletionGolden(t *testing.T) {
	for _, shell := range completion.Shells {
		golden(t, "completion_"+shell, script(t, shell))
	}
}

// Every command and flag the parser defines must be in every script.
func TestCompletionCoversTheParser(t *testing.T) {
	// block cuts one command's part out of a bash or zsh script.
	block := func(s, name, indent string) string {
		m := regexp.MustCompile(`(?ms)^` + indent + name + `\)\n(.*?)^` + indent + `    ;;\n`).FindStringSubmatch(s)
		if m == nil {
			t.Fatalf("no block for %s", name)
		}
		return m[1]
	}
	bash, zsh, fish := script(t, "bash"), script(t, "zsh"), script(t, "fish")
	withFlags := 0
	for _, c := range completionCommands() {
		for shell, want := range map[string]string{
			bash: c.Name, zsh: "'" + c.Name + ":", fish: "__fish_use_subcommand' -a " + c.Name + " ",
		} {
			if !strings.Contains(shell, want) {
				t.Errorf("command %s: no %q", c.Name, want)
			}
		}
		if c.Flags == nil {
			continue
		}
		withFlags++
		b, z := block(bash, c.Name, "        "), block(zsh, c.Name, "                ")
		words := strings.Fields(regexp.MustCompile(`compgen -W "([^"]*) --help"`).FindStringSubmatch(b)[1])
		c.Flags.VisitAll(func(f *flag.Flag) {
			dashed, kind := "--"+f.Name, "-l "+f.Name
			if len(f.Name) == 1 {
				dashed, kind = "-"+f.Name, "-s "+f.Name
			}
			if !slices.Contains(words, dashed) {
				t.Errorf("bash %s: no %s", c.Name, dashed)
			}
			if !strings.Contains(z, "'"+dashed+"[") && !strings.Contains(z, "'"+dashed+"=[") {
				t.Errorf("zsh %s: no %s", c.Name, dashed)
			}
			if !strings.Contains(fish, "__fish_seen_subcommand_from "+c.Name+"' "+kind+" ") {
				t.Errorf("fish %s: no %s", c.Name, dashed)
			}
			if v, ok := f.Value.(interface{ Choices() []string }); ok {
				list := strings.Join(v.Choices(), " ")
				if !strings.Contains(b, `-W "`+list+`"`) || !strings.Contains(z, "("+list+")") ||
					!strings.Contains(fish, "-a '"+list+"'") {
					t.Errorf("%s %s: values %q missing", c.Name, dashed, list)
				}
			}
		})
	}
	// run, status, top, report, cleanup, ui, audit and doctor.
	if withFlags != 8 {
		t.Errorf("%d commands with flags", withFlags)
	}
}

// The bash script has to work, not only contain the words.
func TestBashCompletionCompletes(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	source := script(t, "bash")
	for words, want := range map[string]string{
		`nfs-quota-agent au`:                 "audit",
		`nfs-quota-agent status --fo`:        "--format",
		`nfs-quota-agent status --format ""`: "table json",
		`nfs-quota-agent audit --action VER`: "VERIFY_FAILED",
		`nfs-quota-agent completion ""`:      "bash zsh fish",
		`nfs-quota-agent run --audit-log-p`:  "--audit-log-path",
		`nfs-quota-agent help st`:            "status",
		// readline makes "=" a word of its own.
		`nfs-quota-agent audit --action =`:     strings.Join(actionNames(), " "),
		`nfs-quota-agent audit --action = VER`: "VERIFY_FAILED",
		`nfs-quota-agent status --format = j`:  "json",
	} {
		// #nosec G204 -- the generated script and fixed words
		cmd := exec.Command(bash, "-c", source+"\nCOMP_WORDS=("+words+
			"); COMP_CWORD=$((${#COMP_WORDS[@]}-1)); _nfs_quota_agent_completions; echo ${COMPREPLY[*]}")
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Errorf("%s: %q, %v, want %q", words, out, err, want)
		}
	}
}

func actionNames() []string {
	out := make([]string, len(audit.Actions))
	for i, a := range audit.Actions {
		out[i] = string(a)
	}
	return out
}
