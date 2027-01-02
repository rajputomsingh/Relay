package main

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStartupGuide(t *testing.T) {
	root := newRootCmd()
	root.Version = "v1.2.3"
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()

	plain := startupGuide(root, guideStyle{})
	if strings.Contains(plain, "\x1b") || !strings.Contains(plain, "Relay CLI  v1.2.3") {
		t.Fatalf("plain guide must include the build version without escape codes:\n%s", plain)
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
	if strings.ContainsAny(plain, "▀▄█") {
		t.Fatal("block characters in the ASCII fallback")
	}
	for name, style := range map[string]guideStyle{
		"plain":   {},
		"compact": {blocks: true},
		"tall":    {blocks: true, tall: true},
	} {
		t.Run(name, func(t *testing.T) {
			guide := startupGuide(root, style)
			if strings.Contains(guide, "\x1b") || strings.Contains(guide, "█▀▀▀▄") != style.blocks {
				t.Fatalf("unexpected unstyled guide:\n%s", guide)
			}
			if strings.Contains(guide, "▄██▀") != style.tall || strings.Contains(guide, "▄█▀█") != (style.blocks && !style.tall) {
				t.Fatalf("unexpected mascot layout:\n%s", guide)
			}
			rows := 23
			if style.tall {
				rows = 31
			}
			if strings.Count(guide, "\n") > rows-2 {
				t.Errorf("guide leaves no room for the prompt in %d rows", rows)
			}
			for line := range strings.SplitSeq(guide, "\n") {
				if utf8.RuneCountInString(line) >= 80 || strings.TrimRight(line, " ") != line {
					t.Errorf("line wraps or has trailing spaces: %q", line)
				}
			}
			style.ansi = true
			styled := startupGuide(root, style)
			strip := strings.NewReplacer("\x1b[1m", "", "\x1b[2m", "", "\x1b[0m", "")
			if strings.Count(styled, "\x1b[1m") != 4 || strip.Replace(styled) != guide {
				t.Error("styling must preserve all text and use only neutral intensities")
			}
			for i, line := range strings.Split(styled, "\n") {
				wordmark := style.blocks && i < 3
				if strings.Contains(line, "\x1b[2m") != wordmark {
					t.Errorf("only the wordmark should be dim: %q", line)
				}
				if wordmark {
					mark, _, ok := strings.Cut(line, "\x1b[0m")
					if !ok || utf8.RuneCountInString(strip.Replace(mark)) > 2+wordmarkWidth {
						t.Errorf("dim intensity extends past the wordmark: %q", line)
					}
				}
			}
		})
	}
}

func TestCompactBannerFitsEightyColumns(t *testing.T) {
	// Some Windows consoles count the style sequences toward the wrap
	// column. Don't split a logo row, even in the development build.
	root := newRootCmd()
	for _, v := range []string{"0.1.0-dev", "v1.2.3"} {
		root.Version = v
		guide := startupGuide(root, guideStyle{blocks: true, ansi: true})
		for line := range strings.SplitSeq(guide, "\n") {
			if n := utf8.RuneCountInString(line); n >= 80 {
				t.Errorf("line wraps at 80 columns (%d including styles): %q", n, line)
			}
		}
	}
}

func TestSupportsBlocks(t *testing.T) {
	t.Setenv("WT_SESSION", "")
	t.Setenv("LANG", "en_US.utf8")
	t.Setenv("LC_CTYPE", "")
	t.Setenv("LC_ALL", "")
	if !supportsBlocks() {
		t.Error("expected UTF-8 wordmark")
	}
	t.Setenv("LC_CTYPE", "C")
	if supportsBlocks() {
		t.Error("LC_CTYPE should override LANG")
	}
	t.Setenv("LC_ALL", "C.UTF-8")
	if !supportsBlocks() {
		t.Error("LC_ALL should override LC_CTYPE")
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
