package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Column widths include the gap before the next element in the compact banner.
const (
	wordmarkWidth      = 32
	monkeyWidth        = 14
	compactTitleColumn = 2 + wordmarkWidth + monkeyWidth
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
		// Leave two rows for the invocation and the next shell prompt.
		if err != nil || width < 80 || height < 23 || compactTitleColumn+len("Relay CLI  ")+len(root.Version) >= width {
			plain(cmd, args)
			return
		}
		ansi := os.Getenv("NO_COLOR") == "" && (os.Getenv("TERM") != "" || os.Getenv("WT_SESSION") != "")
		style := guideStyle{blocks: supportsBlocks(), tall: height >= 31, ansi: ansi}
		if _, err := io.WriteString(out, startupGuide(root, style)); err != nil {
			cmd.PrintErrln(err)
		}
	}
}

// Use the first effective locale. Block characters should never turn into
// replacement characters on a terminal with a non-UTF-8 locale.
func supportsBlocks() bool {
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if locale := os.Getenv(key); locale != "" {
			name := strings.ToUpper(locale)
			return strings.Contains(name, "UTF-8") || strings.Contains(name, "UTF8")
		}
	}
	return os.Getenv("WT_SESSION") != ""
}

type guideStyle struct {
	blocks, tall, ansi bool
}

func (s guideStyle) writeBanner(b *strings.Builder, title string) {
	const first, second = "Webhook delivery", "infrastructure"
	if !s.blocks {
		fmt.Fprintf(b, "  %s\n  %s\n", title, first+" "+second)
		return
	}

	// Let the terminal pick the shades. Fixed greys can disappear on a light theme.
	dim, reset := "", ""
	if s.ansi {
		dim, reset = "\x1b[2m", "\x1b[0m"
	}
	wordmark := [...]string{
		"█▀▀▀▄ █▀▀▀▀ █     ▄▀▀▀▄ ▀▄ ▄▀",
		"█▀▀█  █▀▀▀  █     █▀▀▀█   █",
		"▀   ▀ ▀▀▀▀▀ ▀▀▀▀▀ ▀   ▀   ▀",
	}
	if !s.tall {
		// A smaller mark keeps both the identity and command list on one screen.
		monkey := [...]string{"▄█▀█▀▀█▀█▄", "▀█▄ ██ ▄█▀", "   ▀██▀"}
		for i, label := range []string{title, first, second} {
			fmt.Fprintf(b, "  %s%-*s%s%-*s%s\n", dim, wordmarkWidth, wordmark[i], reset, monkeyWidth, monkey[i], label)
		}
		return
	}

	for _, row := range wordmark {
		fmt.Fprintln(b, "  "+dim+row+reset)
	}
	fmt.Fprintln(b)
	fmt.Fprintln(b, "  ▄██▀ ▄███▄▄▄▄███▄ ▀██▄")
	fmt.Fprintln(b, "  ███ ██  █████  ███ ███   "+title)
	fmt.Fprintln(b, "   ▀  ██   ████   ██  ▀    "+first)
	fmt.Fprintln(b, "       ▀████▀▀████▀        "+second)
	fmt.Fprintln(b, "        ██████████")
	fmt.Fprintln(b, "        ▀████████▀")
	fmt.Fprintln(b, "         ▀▀████▀")
}

func startupGuide(root *cobra.Command, style guideStyle) string {
	bold, reset := "", ""
	if style.ansi {
		bold, reset = "\x1b[1m", "\x1b[0m"
	}
	var b strings.Builder
	style.writeBanner(&b, bold+"Relay CLI  "+root.Version+reset)
	fmt.Fprintf(&b, "\n  %s <command> [flags]\n", root.Name())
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
