package main

// --view: browse session transcripts of past sandbox runs and open one
// in pi's TUI (pi --session <file>).

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/charmbracelet/huh"
)

// runView never returns: it execs pi on the chosen session or exits.
func runView() {
	home, err := os.UserHomeDir()
	if err != nil {
		fatal("error: %v", err)
	}
	root := filepath.Join(home, ".chuckpi", "runs")

	type session struct {
		label string
		path  string // session .jsonl
		ws    string // run workspace dir
	}
	var sessions []session

	runs, _ := os.ReadDir(root)
	sort.Slice(runs, func(i, j int) bool { return runs[i].Name() > runs[j].Name() }) // newest first
	for _, run := range runs {
		if !run.IsDir() {
			continue
		}
		runDir := filepath.Join(root, run.Name())
		files, _ := filepath.Glob(filepath.Join(runDir, "sessions", "*", "*.jsonl"))
		sort.Strings(files)
		for _, f := range files {
			label := run.Name()
			if s := sessionSnippet(f); s != "" {
				label += "  " + s
			}
			sessions = append(sessions, session{label: label, path: f, ws: filepath.Join(runDir, "workspace")})
		}
	}
	if len(sessions) == 0 {
		fatal("no sandbox run sessions found under %s (run chuckpi --docker first)", root)
	}

	selected := sessions[0]
	if len(sessions) > 1 {
		opts := make([]huh.Option[int], len(sessions))
		for i, s := range sessions {
			opts[i] = huh.NewOption(s.label, i)
		}
		var idx int
		if err := huh.NewSelect[int]().
			Title("Select a sandbox run session").
			Options(opts...).
			Value(&idx).
			Run(); err != nil {
			fatal("selection cancelled")
		}
		selected = sessions[idx]
	}

	// Run pi from the run's workspace so relative paths from the
	// transcript resolve against that run's files.
	if info, err := os.Stat(selected.ws); err == nil && info.IsDir() {
		os.Chdir(selected.ws)
	}
	pi, err := exec.LookPath("pi")
	if err != nil {
		fatal("pi not found in PATH")
	}
	args := []string{"pi", "--session", selected.path}
	if err := syscall.Exec(pi, args, os.Environ()); err != nil {
		fatal("failed to exec pi: %v", err)
	}
}

// sessionSnippet returns a short preview of the first user message in a
// pi session file.
func sessionSnippet(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	var line struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			continue
		}
		if line.Type != "message" || line.Message.Role != "user" {
			continue
		}
		for _, c := range line.Message.Content {
			if c.Type != "text" || strings.TrimSpace(c.Text) == "" {
				continue
			}
			snippet := strings.Join(strings.Fields(c.Text), " ")
			if len(snippet) > 60 {
				snippet = snippet[:60] + "…"
			}
			return snippet
		}
	}
	return ""
}
