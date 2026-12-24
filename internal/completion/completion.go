/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package completion provides shell completion scripts for the nfs-quota-agent CLI.
// It supports generating completion scripts for Bash, Zsh, and Fish shells.
package completion

import (
	"flag"
	"fmt"
	"os"
)

// Command is a subcommand as the CLI parser defines it.
type Command struct {
	Name    string
	Summary string
	Flags   *flag.FlagSet // nil for a command without flags
	Args    []string      // accepted positional arguments
}

// Shells are the supported shells.
var Shells = []string{"bash", "zsh", "fish"}

// RunCompletion outputs shell completion script
func RunCompletion(args []string, commands []Command) {
	if len(args) == 0 {
		fmt.Println("Usage: nfs-quota-agent completion <shell>")
		fmt.Println("\nSupported shells:")
		fmt.Println("  bash    Generate bash completion script")
		fmt.Println("  zsh     Generate zsh completion script")
		fmt.Println("  fish    Generate fish completion script")
		fmt.Println("\nExamples:")
		fmt.Println("  # Bash (add to ~/.bashrc)")
		fmt.Println("  source <(nfs-quota-agent completion bash)")
		fmt.Println("")
		fmt.Println("  # Zsh (add to ~/.zshrc)")
		fmt.Println("  source <(nfs-quota-agent completion zsh)")
		fmt.Println("")
		fmt.Println("  # Fish")
		fmt.Println("  nfs-quota-agent completion fish | source")
		fmt.Println("")
		fmt.Println("  # Or install permanently:")
		fmt.Println("  # Bash")
		fmt.Println("  nfs-quota-agent completion bash > /etc/bash_completion.d/nfs-quota-agent")
		fmt.Println("")
		fmt.Println("  # Zsh")
		fmt.Println(`  nfs-quota-agent completion zsh > "${fpath[1]}/_nfs-quota-agent"`)
		fmt.Println("")
		fmt.Println("  # Fish")
		fmt.Println("  nfs-quota-agent completion fish > ~/.config/fish/completions/nfs-quota-agent.fish")
		return
	}

	switch args[0] {
	case "bash":
		fmt.Print(Bash(commands))
	case "zsh":
		fmt.Print(Zsh(commands))
	case "fish":
		fmt.Print(Fish(commands))
	default:
		fmt.Fprintf(os.Stderr, "Unknown shell: %s\n", args[0])
		fmt.Fprintf(os.Stderr, "Supported shells: bash, zsh, fish\n")
		os.Exit(1)
	}
}
