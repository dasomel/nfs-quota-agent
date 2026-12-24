package completion

import (
	"fmt"
	"strings"
)

// Bash returns the bash completion script.
func Bash(commands []Command) string {
	var b strings.Builder
	names := make([]string, len(commands))
	for i, c := range commands {
		names[i] = c.Name
	}
	fmt.Fprintf(&b, `# bash completion for nfs-quota-agent

_nfs_quota_agent_completions() {
    local cur prev cmd i
    COMPREPLY=()
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"
    # readline splits --flag=value at "=", which is then a word of its own
    if [[ "$cur" == "=" ]]; then
        cur=""
    elif [[ "$prev" == "=" ]]; then
        prev="${COMP_WORDS[COMP_CWORD-2]}"
    fi

    # Determine which command is being used
    cmd=""
    for ((i=1; i < COMP_CWORD; i++)); do
        case "${COMP_WORDS[i]}" in
            %s)
                cmd="${COMP_WORDS[i]}"
                break
                ;;
        esac
    done

    # If no command yet, suggest commands
    if [[ -z "$cmd" ]]; then
        if [[ "$cur" == -* ]]; then
            COMPREPLY=( $(compgen -W "--help -h --version -v" -- "$cur") )
        else
            COMPREPLY=( $(compgen -W "%s" -- "$cur") )
        fi
        return 0
    fi

    case "$cmd" in
`, strings.Join(names, "|"), strings.Join(names, " "))

	for _, c := range commands {
		opts := options(c.Flags)
		if c.Flags == nil {
			if len(c.Args) > 0 {
				fmt.Fprintf(&b, "        %s)\n            COMPREPLY=( $(compgen -W \"%s\" -- \"$cur\") )\n            ;;\n",
					c.Name, strings.Join(c.Args, " "))
			}
			continue
		}
		var flags []string
		for _, o := range opts {
			flags = append(flags, o.dashed())
		}
		fmt.Fprintf(&b, "        %s)\n            if [[ \"$cur\" == -* ]]; then\n"+
			"                COMPREPLY=( $(compgen -W \"%s --help\" -- \"$cur\") )\n            fi\n"+
			"            case \"$prev\" in\n", c.Name, strings.Join(flags, " "))
		for _, o := range opts {
			var reply string
			switch {
			case !o.takesArg:
				continue
			case len(o.values) > 0:
				reply = fmt.Sprintf(`-W "%s"`, strings.Join(o.values, " "))
			case o.dir:
				reply = "-d"
			case o.file:
				reply = "-f"
			default:
				continue
			}
			fmt.Fprintf(&b, "                %s)\n                    COMPREPLY=( $(compgen %s -- \"$cur\") )\n"+
				"                    ;;\n", o.dashed(), reply)
		}
		b.WriteString("            esac\n            ;;\n")
	}
	b.WriteString(`    esac

    return 0
}

complete -F _nfs_quota_agent_completions nfs-quota-agent
`)
	return b.String()
}

// zshText escapes a description for an _arguments spec in single quotes.
var zshText = strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, ":", `\:`, "'", `'\''`)

// Zsh returns the zsh completion script.
func Zsh(commands []Command) string {
	var b strings.Builder
	b.WriteString("#compdef nfs-quota-agent\n\n_nfs_quota_agent() {\n    local -a commands\n\n    commands=(\n")
	for _, c := range commands {
		fmt.Fprintf(&b, "        '%s:%s'\n", c.Name, zshText.Replace(c.Summary))
	}
	b.WriteString(`    )

    _arguments -C \
        '1:command:->command' \
        '*::options:->options'

    case $state in
        command)
            _describe -t commands 'nfs-quota-agent commands' commands
            ;;
        options)
            case $words[1] in
`)
	for _, c := range commands {
		if c.Flags == nil {
			if len(c.Args) > 0 {
				fmt.Fprintf(&b, "                %s)\n                    _values '%s argument' %s\n                    ;;\n",
					c.Name, c.Name, strings.Join(c.Args, " "))
			}
			continue
		}
		fmt.Fprintf(&b, "                %s)\n                    _arguments \\\n", c.Name)
		for _, o := range options(c.Flags) {
			name := o.dashed()
			if o.takesArg && len(o.name) > 1 {
				name += "=" // complete both --flag=value and --flag value
			}
			spec := fmt.Sprintf("%s[%s]", name, zshText.Replace(o.usage))
			if o.takesArg {
				action := ""
				switch {
				case len(o.values) > 0:
					action = "(" + strings.Join(o.values, " ") + ")"
				case o.dir:
					action = "_directories"
				case o.file:
					action = "_files"
				}
				spec += ":" + o.name + ":" + action
			}
			fmt.Fprintf(&b, "                        '%s' \\\n", spec)
		}
		b.WriteString("                        '--help[Show help]'\n                    ;;\n")
	}
	b.WriteString("            esac\n            ;;\n    esac\n}\n\n_nfs_quota_agent \"$@\"\n")
	return b.String()
}

var fishText = strings.NewReplacer(`\`, `\\`, "'", `\'`)

// Fish returns the fish completion script.
func Fish(commands []Command) string {
	var b strings.Builder
	b.WriteString("# fish completion for nfs-quota-agent\n\n# Disable file completion by default\n" +
		"complete -c nfs-quota-agent -f\n\n# Commands\n")
	for _, c := range commands {
		fmt.Fprintf(&b, "complete -c nfs-quota-agent -n '__fish_use_subcommand' -a %s -d '%s'\n",
			c.Name, fishText.Replace(c.Summary))
	}
	for _, c := range commands {
		seen := fmt.Sprintf("complete -c nfs-quota-agent -n '__fish_seen_subcommand_from %s'", c.Name)
		if c.Flags == nil {
			if len(c.Args) > 0 {
				fmt.Fprintf(&b, "\n%s -a '%s'\n", seen, strings.Join(c.Args, " "))
			}
			continue
		}
		fmt.Fprintf(&b, "\n# %s command options\n", c.Name)
		for _, o := range options(c.Flags) {
			kind := "-l"
			if len(o.name) == 1 {
				kind = "-s"
			}
			fmt.Fprintf(&b, "%s %s %s -d '%s'", seen, kind, o.name, fishText.Replace(o.usage))
			if o.takesArg {
				b.WriteString(" -r")
				switch {
				case len(o.values) > 0:
					fmt.Fprintf(&b, " -a '%s'", strings.Join(o.values, " "))
				case o.dir:
					b.WriteString(" -a '(__fish_complete_directories)'")
				case o.file:
					b.WriteString(" -F")
				}
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}
