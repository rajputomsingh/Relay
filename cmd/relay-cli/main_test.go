package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestStartupGuide(t *testing.T) {
	root := newRootCmd()
	root.Version = "v1.2.3"
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()

	plain := startupGuide(root, false)
	if strings.Contains(plain, "\x1b") || !strings.Contains(plain, "Relay CLI  v1.2.3") {
		t.Fatalf("plain guide must include the build version without color escapes:\n%s", plain)
	}
	for _, cmd := range root.Commands() {
		if !strings.Contains(plain, "    "+cmd.Name()+" ") {
			t.Errorf("missing command %q", cmd.Name())
		}
	}
	for _, flag := range []string{"--api-key", "--api-url", "--help", "--version"} {
		if !strings.Contains(plain, flag) {
			t.Errorf("missing flag %q", flag)
		}
	}
	for line := range strings.SplitSeq(plain, "\n") {
		if len(line) > 80 {
			t.Errorf("line wraps in an 80-column terminal: %q", line)
		}
	}
	colored := startupGuide(root, true)
	strip := strings.NewReplacer("\x1b[1m", "", "\x1b[36m", "", "\x1b[0m", "")
	if colored == plain || strip.Replace(colored) != plain {
		t.Error("color should change only the styling")
	}
}

func TestPipedHelpKeepsCobraOutput(t *testing.T) {
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--help"})
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), cmd.Short+"\n") || !strings.Contains(out.String(), "Available Commands:") {
		t.Errorf("unexpected piped help:\n%s", out.String())
	}
}
