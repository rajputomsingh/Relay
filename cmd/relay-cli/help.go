package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Keep the compact title and its wordmark on the same line.
const compactTitleColumn = 35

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
		color := os.Getenv("NO_COLOR") == "" && (os.Getenv("TERM") != "" || os.Getenv("WT_SESSION") != "")
		style := guideStyle{blocks: supportsBlocks(), tall: height >= 30, color: color}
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
	blocks, tall, color bool
}

func (s guideStyle) writeBanner(b *strings.Builder, title string) {
	const about = "Webhook delivery infrastructure"
	if !s.blocks {
		fmt.Fprintf(b, "  %s\n  %s\n", title, about)
		return
	}

	wordmark := [...]string{
		"█▀▀▀▄ █▀▀▀▀ █     ▄▀▀▀▄ ▀▄ ▄▀",
		"█▀▀█  █▀▀▀  █     █▀▀▀█   █",
		"▀   ▀ ▀▀▀▀▀ ▀▀▀▀▀ ▀   ▀   ▀",
	}
	pulse := func(line string) string {
		if !s.color {
			return line
		}
		return "\x1b[36m" + line + "\x1b[0m"
	}
	if !s.tall {
		for i, label := range []string{title, about, pulse("----------/\\/\\-------------")} {
			fmt.Fprintf(b, "  %-*s%s\n", compactTitleColumn-2, wordmark[i], label)
		}
		return
	}

	for _, row := range wordmark {
		fmt.Fprintln(b, "  "+row)
	}
	fmt.Fprintln(b)
	fmt.Fprintln(b, "  ▄██▀ ▄▄████▄▄████▄▄ ▀██▄")
	fmt.Fprintln(b, "  ██▀ ██▀  ▄ ██   ▄▀██ ▀██   "+title)
	fmt.Fprintln(b, "   ▀  ██▄   ▄██▄   ▄██  ▀    "+about)
	fmt.Fprintln(b, "       ▀▀███▀██▀███▀▀        "+pulse("----------/\\    /----------"))
	fmt.Fprintln(b, "         ██████████          "+pulse("            \\  /"))
	fmt.Fprintln(b, "          ▀██████▀           "+pulse("             \\/"))
}

func startupGuide(root *cobra.Command, style guideStyle) string {
	bold, reset := "", ""
	if style.color {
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
