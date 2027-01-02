package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Only replace root help on a terminal. Keep Cobra's output for pipes,
// completions, subcommands and terminals too small to fit the guide.
func terminalHelp(root *cobra.Command) func(*cobra.Command, []string) {
	plain := root.HelpFunc()
	return func(cmd *cobra.Command, args []string) {
		out, ok := cmd.OutOrStdout().(*os.File)
		if cmd != root || !ok || os.Getenv("TERM") == "dumb" {
			plain(cmd, args)
			return
		}
		width, height, err := term.GetSize(int(out.Fd()))
		if err != nil || width < 80 || height < 21 {
			plain(cmd, args)
			return
		}
		color := os.Getenv("NO_COLOR") == "" && (os.Getenv("TERM") != "" || os.Getenv("WT_SESSION") != "")
		if _, err := io.WriteString(out, startupGuide(root, color)); err != nil {
			cmd.PrintErrln(err)
		}
	}
}

func startupGuide(root *cobra.Command, color bool) string {
	cyan, bold, reset := "", "", ""
	if color {
		cyan, bold, reset = "\x1b[36m", "\x1b[1m", "\x1b[0m"
	}
	var b strings.Builder
	line := func(mark, text string) {
		fmt.Fprintf(&b, "  %s%-17s%s  %s\n", cyan, mark, reset, text)
	}
	line(`     /\`, bold+"Relay CLI"+reset+"  "+root.Version)
	line(`----/  \    /----`, "Local webhook development")
	fmt.Fprintf(&b, "  %s        \\  /%s\n", cyan, reset)
	line(`         \/`, root.Name()+" <command> [flags]")

	fmt.Fprintf(&b, "\n  %s%-42s%s%s\n", bold, "Workflow", "Try a command", reset)
	steps := []struct{ name, description, example string }{
		{"login", "Save your API key", "--help"},
		{"endpoints", "Manage destinations", "list"},
		{"events", "Send and track events", "list --limit 5"},
		{"listen", "Forward events locally", "--help"},
	}
	shown := make(map[string]bool)
	for _, s := range steps {
		fmt.Fprintf(&b, "    %-13s%-27s%s %s %s\n", s.name, s.description, root.Name(), s.name, s.example)
		shown[s.name] = true
	}

	fmt.Fprintf(&b, "\n  %sTools%s\n", bold, reset)
	for _, cmd := range root.Commands() {
		if !shown[cmd.Name()] && (cmd.IsAvailableCommand() || cmd.Name() == "help") {
			fmt.Fprintf(&b, "    %-13s%s\n", cmd.Name(), cmd.Short)
		}
	}
	fmt.Fprintf(&b, "\n  %sFlags%s\n%s", bold, reset, root.LocalFlags().FlagUsages())
	return b.String()
}
