package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/huh"
)

const (
	defaultBaseURL = "https://llm.sherick.me"
	wakeTimeout    = 5 * time.Minute
	pollInterval   = 10 * time.Second
)

var (
	baseURL       = defaultBaseURL
	modelID       string
	dockerMode    bool
	dockerRebuild bool
	viewMode      bool
	noWake        bool
	braveSearch   bool
	braveUnsafe   bool
	copyPaths     []string
	mountPaths    []string
)

func main() {
	// Manually extract known flags, pass everything else through to pi unchanged
	// (Go's flag.Parse swallows unknown short flags like -p)
	var remaining []string
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if strings.HasPrefix(arg, "-") {
			if arg == "-base-url" || arg == "--base-url" {
				if i+1 < len(os.Args) {
					baseURL = os.Args[i+1]
					i++
				}
				continue
			}
			if arg == "-model" || arg == "--model" {
				if i+1 < len(os.Args) {
					modelID = os.Args[i+1]
					i++
				}
				continue
			}
			if arg == "-docker" || arg == "--docker" {
				dockerMode = true
				continue
			}
			if arg == "-view" || arg == "--view" {
				viewMode = true
				continue
			}
			if arg == "-no-wake" || arg == "--no-wake" {
				noWake = true
				continue
			}
			if arg == "-brave-search" || arg == "--brave-search" {
				braveSearch = true
				continue
			}
			if arg == "-brave-search-unsafe" || arg == "--brave-search-unsafe" {
				braveSearch = true
				braveUnsafe = true
				continue
			}
			if arg == "-docker-rebuild" || arg == "--docker-rebuild" {
				dockerMode = true
				dockerRebuild = true
				continue
			}
			if arg == "-copy" || arg == "--copy" {
				if i+1 < len(os.Args) {
					copyPaths = append(copyPaths, os.Args[i+1])
					i++
				}
				continue
			}
			if arg == "-mount" || arg == "--mount" {
				if i+1 < len(os.Args) {
					mountPaths = append(mountPaths, os.Args[i+1])
					i++
				}
				continue
			}
		}
		remaining = append(remaining, arg)
	}

	// If --help is passed, print chuckpi's own help, skip wake/model
	// selection, and let pi append its help below.
	skipSetup := false
	for _, arg := range remaining {
		if arg == "--help" || arg == "-help" || arg == "-h" {
			skipSetup = true
			break
		}
	}

	if braveSearch && dockerMode && !braveUnsafe {
		fmt.Fprintln(os.Stderr, "error: --brave-search needs --brave-search-unsafe to run under --docker — it opens general web egress (DNS + HTTP/HTTPS to any host) instead of the chuck-only lockdown. Filesystem isolation is unaffected.")
		os.Exit(1)
	}

	if skipSetup {
		printChuckpiHelp()
	} else if viewMode {
		runView() // never returns
	} else if dockerMode {
		runDocker(remaining) // never returns
	} else if len(copyPaths) > 0 || len(mountPaths) > 0 {
		fmt.Fprintln(os.Stderr, "error: --copy/--mount require --docker")
		os.Exit(1)
	}

	if !skipSetup {
		key := os.Getenv("LLM_API_KEY")
		if key == "" {
			fmt.Fprintln(os.Stderr, "error: LLM_API_KEY not set")
			os.Exit(1)
		}

		if !checkHealth(key) {
			fmt.Println("chuck is offline — sending wake packet...")
			if err := sendWake(key); err != nil {
				fmt.Fprintf(os.Stderr, "wake request failed: %v\n", err)
			}

			ready := spinUntil("Waiting for chuck to boot...", wakeTimeout, func() bool {
				return checkHealth(key)
			})
			if !ready {
				fmt.Fprintln(os.Stderr, "timed out waiting for chuck — is it plugged in?")
				os.Exit(1)
			}
		}

		models, err := listModels(key)
		if err != nil {
			fmt.Fprintln(os.Stderr, "failed to list models:", err)
			os.Exit(1)
		}
		if len(models) == 0 {
			fmt.Fprintln(os.Stderr, "no models found")
			os.Exit(1)
		}

		// Use model.ID for display (comparable), store full modelDetails
		selected := modelID
		if selected == "" {
			// Default the picker to whatever pi is currently configured with
			// (the last model chuckpi wrote), not the alphabetical first entry.
			if cur := currentPiDefaultModel(); cur != "" {
				for _, m := range models {
					if m.ID == cur {
						selected = cur
						break
					}
				}
			}
			if len(models) == 1 {
				selected = models[0].ID
			} else {
				opts := make([]huh.Option[string], len(models))
				for i, m := range models {
					opts[i] = huh.NewOption(m.ID, m.ID)
				}
				if err := huh.NewSelect[string]().
					Title("Select a model").
					Options(opts...).
					Value(&selected).
					Run(); err != nil {
					fmt.Fprintln(os.Stderr, "selection cancelled")
					os.Exit(1)
				}
			}
		}

		// Get the full model details for the selected ID. Without this check a
		// stale --model name would silently configure pi with a model the
		// server no longer serves, and every completion would 404.
		selectedModel := modelsByID(selected)
		if selectedModel.ID == "" {
			fmt.Fprintf(os.Stderr, "model %q not found on %s — run without --model to pick from the available models\n", selected, baseURL)
			os.Exit(1)
		}
		if err := configurePi(selectedModel, key); err != nil {
			fmt.Fprintln(os.Stderr, "failed to configure pi:", err)
			os.Exit(1)
		}

		patchLoopGuardConfig()
	}

	if braveSearch && !skipSetup {
		ext, err := braveSearchExtensionPath()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		remaining = append(remaining, "-e", ext)
	}

	if os.Getenv("CHUCKPI_NO_WAKE") != "" {
		noWake = true
	}

	// Load the wake-on-send extension so chuck is woken automatically if it
	// suspends mid-session (see extensions/chuck-wake). Skipped for --help
	// and when disabled with --no-wake.
	env := os.Environ()
	if !skipSetup && !noWake {
		if ext, err := chuckWakeExtensionPath(); err != nil {
			fmt.Fprintln(os.Stderr, "warning: wake-on-send disabled:", err)
		} else {
			remaining = append(remaining, "-e", ext)
			env = append(env, "CHUCKPI_BASE_URL="+baseURL)
		}
	}

	// Exec pi (runs for both skipSetup and normal paths)
	pi, err := exec.LookPath("pi")
	if err != nil {
		fmt.Fprintln(os.Stderr, "pi not found in PATH")
		os.Exit(1)
	}
	args := append([]string{"pi"}, remaining...)
	if err := syscall.Exec(pi, args, env); err != nil {
		fmt.Fprintln(os.Stderr, "failed to exec pi:", err)
		os.Exit(1)
	}
}

func printChuckpiHelp() {
	fmt.Print(`chuckpi — pi wired to chuck (llama-server behind llm.sherick.me)

Wakes chuck if it is suspended, configures the chuck provider for pi,
then runs pi with all remaining arguments. Requires LLM_API_KEY.

chuckpi flags (everything else is passed through to pi):
  --base-url URL     chuck endpoint (default ` + defaultBaseURL + `)
  --model ID         model to use (skips the interactive picker)
  --docker           run everything in a throwaway container whose
                     network egress is firewalled to chuck only —
                     safe for long unattended runs
  --mount DIR        bind-mount a directory read-write into the sandbox
                     at /workspace/<name>; the agent works on your real
                     files but cannot reach anything outside the
                     directory (repeatable; requires --docker)
  --copy PATH        copy a file/dir into the sandbox workspace instead,
                     leaving the original untouchable; @file attachments
                     are copied in automatically
                     (repeatable; requires --docker)
  --no-wake          disable the wake-on-send extension for this run
                     (normally chuck is auto-woken whenever you send a
                     message and it has suspended mid-session)
  --docker-rebuild   force a rebuild of the sandbox image (normally
                     rebuilt automatically when pi is upgraded)
  --view             browse past sandbox runs and open a session
                     transcript in pi
  --brave-search     enable the pi-brave-search extension for this run
                     (web search + page content fetch via Brave Search
                     API; disabled by default). Requires BRAVE_API_KEY.
                     Not available under --docker on its own — see
                     --brave-search-unsafe.
  --brave-search-unsafe
                     like --brave-search, but also works under --docker:
                     trades the chuck-only egress lockdown for general
                     web egress (DNS + HTTP/HTTPS to any host) so the
                     extension can actually reach search results.
                     Filesystem isolation (--mount/--copy) is unaffected.

environment:
  LLM_API_KEY        bearer token for chuck (required)
  CHUCKPI_REPO       chuckpi checkout used to build the sandbox image
                     (default ~/code/chuckpi)
  CHUCKPI_SHELL=1    with --docker: open a bash shell inside the
                     sandbox instead of running pi
  CHUCKPI_NO_WAKE    if set, disables the wake-on-send extension
                     (same as --no-wake)

Sandbox runs keep their workspace and pi session history in
~/.chuckpi/runs/<timestamp>/. See ~/code/chuckpi/README.md for details.

──────────────────────── pi help follows ────────────────────────

`)
}

// chuckWakeExtensionPath resolves the on-disk entry point of the bundled
// chuck-wake extension (extensions/chuck-wake/index.ts), which pi loads via
// -e to wake chuck on message-send when it has suspended mid-session. It is
// checked into the chuckpi repo rather than installed as an npm package, so
// look for it relative to the repo (CHUCKPI_REPO or ~/code/chuckpi), the
// docker image's install path, and the running binary's directory.
func chuckWakeExtensionPath() (string, error) {
	const rel = "extensions/chuck-wake/index.ts"
	var candidates []string
	if repo := os.Getenv("CHUCKPI_REPO"); repo != "" {
		candidates = append(candidates, filepath.Join(repo, rel))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "code", "chuckpi", rel))
	}
	// Install path baked into the docker sandbox image (see Dockerfile).
	candidates = append(candidates, filepath.Join("/usr/local/share/chuckpi", rel))
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), rel))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("chuck-wake extension not found (looked in: %s) — set CHUCKPI_REPO", strings.Join(candidates, ", "))
}

// braveSearchExtensionPath resolves the on-disk entry point of the
// pi-brave-search extension (installed via `pi install npm:pi-brave-search`
// but disabled by default in settings.json's packages list) so it can be
// loaded explicitly with pi's `-e` flag for this run only.
func braveSearchExtensionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	pkgDir := filepath.Join(home, ".pi", "agent", "npm", "node_modules", "pi-brave-search")

	data, err := os.ReadFile(filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return "", fmt.Errorf("pi-brave-search not installed (%w) — run: pi install npm:pi-brave-search", err)
	}

	var pkg struct {
		Pi struct {
			Extensions []string `json:"extensions"`
		} `json:"pi"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", fmt.Errorf("pi-brave-search package.json: %w", err)
	}
	if len(pkg.Pi.Extensions) == 0 {
		return "", fmt.Errorf("pi-brave-search package.json has no pi.extensions entry")
	}

	ext := filepath.Join(pkgDir, pkg.Pi.Extensions[0])
	if _, err := os.Stat(ext); err != nil {
		return "", fmt.Errorf("pi-brave-search extension file missing: %w", err)
	}
	return ext, nil
}

// loopGuardOverrides are DEFAULT_CONFIG field values chuckpi enforces on
// the loop-guard extension (github.com/isr4el-silv4/loop-guard) every run.
// The extension has no config-file override mechanism — only a hardcoded
// DEFAULT_CONFIG in config.ts and an in-session /loop-guard command — so
// hand-editing config.ts doesn't survive the package being reinstalled/
// updated. Patching it here means it's re-applied on every run instead.
var loopGuardOverrides = map[string]int{
	"resultStagnationThreshold": 10,
	"blockAfter":                5,
	"blockBeforeTerminate":      10,
}

// patchLoopGuardConfig rewrites loopGuardOverrides into the installed
// loop-guard extension's DEFAULT_CONFIG. No-op if the extension isn't
// installed; a write failure is reported but not fatal since it's an
// enhancement, not something chuckpi depends on to run.
func patchLoopGuardConfig() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	path := filepath.Join(home, ".pi", "agent", "npm", "node_modules", "@isr4el-silv4", "loop-guard", "config.ts")
	data, err := os.ReadFile(path)
	if err != nil {
		return // extension not installed
	}

	patched := string(data)
	for field, want := range loopGuardOverrides {
		re := regexp.MustCompile(`(?m)^(\s*` + field + `:\s*)\d+(,?\s*)$`)
		patched = re.ReplaceAllString(patched, fmt.Sprintf("${1}%d${2}", want))
	}

	if patched != string(data) {
		if err := os.WriteFile(path, []byte(patched), 0644); err != nil {
			fmt.Fprintln(os.Stderr, "warning: failed to patch loop-guard config:", err)
		}
	}
}

// spinUntil shows a spinner while polling fn every pollInterval until it
// returns true or the timeout is reached.
func spinUntil(title string, timeout time.Duration, fn func() bool) bool {
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	done := make(chan bool, 1)
	go func() {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if fn() {
				done <- true
				return
			}
			time.Sleep(pollInterval)
		}
		done <- false
	}()
	for i := 0; ; i++ {
		select {
		case result := <-done:
			fmt.Printf("\r%s\n", strings.Repeat(" ", len(title)+4))
			return result
		default:
			fmt.Printf("\r%s %s", frames[i%len(frames)], title)
			time.Sleep(100 * time.Millisecond)
		}
	}
}

func checkHealth(key string) bool {
	client := &http.Client{Timeout: 8 * time.Second}
	req, _ := http.NewRequest("GET", baseURL+"/health", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var result struct {
		Status string `json:"status"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	return result.Status == "ok"
}

func sendWake(key string) error {
	client := &http.Client{Timeout: 15 * time.Second}
	req, _ := http.NewRequest("POST", baseURL+"/admin/api/wake", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		fmt.Println("(wake already sent recently — just waiting)")
	}
	return nil
}

// modelDetails holds the model info with dynamic context window
type modelDetails struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	Tags          []string `json:"tags,omitempty"`
}

func parseFullModels(data []fullModel) []modelDetails {
	models := make([]modelDetails, len(data))
	for i, m := range data {
		// Extract context window from meta.n_ctx if available
		ctx := m.Meta.NCTX
		if ctx == 0 {
			ctx = 131072 // default fallback
		}
		// Get input modalities from architecture, fallback to "text"
		input := m.Architecture.InputModalities
		if len(input) == 0 {
			input = []string{"text"}
		}

		models[i] = modelDetails{
			ID:            m.ID,
			Name:          m.ID, // use ID as name, or could derive from tags
			Input:         input,
			ContextWindow: ctx,
			Tags:          m.Tags,
		}
	}
	return models
}

// listModels returns full model details from the API
func listModels(key string) ([]modelDetails, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", baseURL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result struct {
		Data []fullModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	models := parseFullModels(result.Data)
	// Cache models for lookup
	for _, m := range models {
		allModels[m.ID] = m
	}
	return models, nil
}

// modelsByID finds a model by ID (used for TUI selection)
func modelsByID(id string) modelDetails {
	// Use a map for lookup
	return allModels[id]
}

// fullModel holds the complete model metadata from the API
type fullModel struct {
	ID           string   `json:"id"`
	Tags         []string `json:"tags"`
	Aliases      []string `json:"aliases"`
	Architecture struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	Meta struct {
		// Only decode what we use; other meta fields have changed types
		// across llama.cpp versions (e.g. vocab_type int -> bool in b10920),
		// and unknown fields are ignored by encoding/json.
		NCTX int `json:"n_ctx"`
	} `json:"meta,omitempty"`
	Status struct {
		Value string   `json:"value"`
		Args  []string `json:"args"`
	} `json:"status"`
}

// allModels caches the models from listModels for lookup
var allModels map[string]modelDetails

func init() {
	allModels = make(map[string]modelDetails)
}

// currentPiDefaultModel returns the model pi is currently configured to use
// (~/.pi/agent/settings.json defaultModel), or "" if unset or unreadable.
func currentPiDefaultModel() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "settings.json"))
	if err != nil {
		return ""
	}
	var s struct {
		DefaultModel string `json:"defaultModel"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return ""
	}
	return s.DefaultModel
}

type cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// configurePi writes the chuck provider into models.json and points
// settings.json at it. Both files are edited as raw JSON maps rather
// than fixed structs, so fields pi itself writes but chuckpi doesn't
// know about (settings.json's theme, packages, etc.; any future
// models.json top-level key) survive the round-trip untouched instead
// of being silently dropped.
func configurePi(modelDetails modelDetails, key string) error {
	home, _ := os.UserHomeDir()
	piDir := filepath.Join(home, ".pi", "agent")

	// models.json: merge the chuck provider into providers, preserving
	// other providers and any other top-level key.
	modelsPath := filepath.Join(piDir, "models.json")
	modelsRaw := map[string]json.RawMessage{}
	if data, err := os.ReadFile(modelsPath); err == nil {
		json.Unmarshal(data, &modelsRaw)
	}
	providers := map[string]provider{}
	if raw, ok := modelsRaw["providers"]; ok {
		json.Unmarshal(raw, &providers)
	}

	// Build model name with optional tags
	modelName := "chuck / " + modelDetails.ID
	if len(modelDetails.Tags) > 0 {
		tags := strings.Join(modelDetails.Tags, ", ")
		modelName = modelName + " [" + tags + "]"
	}

	providers["chuck"] = provider{
		BaseURL:    baseURL + "/v1",
		API:        "openai-completions",
		APIKey:     key,
		AuthHeader: true,
		Compat: compat{
			SupportsDeveloperRole:   false,
			SupportsReasoningEffort: false,
			MaxTokensField:          "max_tokens",
		},
		Models: []model{{
			ID:            modelDetails.ID,
			Name:          modelName,
			Reasoning:     false,
			Input:         modelDetails.Input,
			ContextWindow: modelDetails.ContextWindow,
		}},
	}
	providersJSON, err := json.Marshal(providers)
	if err != nil {
		return fmt.Errorf("models.json: %w", err)
	}
	modelsRaw["providers"] = providersJSON
	if err := writeJSON(modelsPath, modelsRaw); err != nil {
		return fmt.Errorf("models.json: %w", err)
	}

	// settings.json: only touch defaultProvider/defaultModel, leave
	// every other key (theme, packages, editorPaddingX, ...) as-is.
	settingsPath := filepath.Join(piDir, "settings.json")
	settingsRaw := map[string]json.RawMessage{}
	if data, err := os.ReadFile(settingsPath); err == nil {
		json.Unmarshal(data, &settingsRaw)
	}
	settingsRaw["defaultProvider"], _ = json.Marshal("chuck")
	settingsRaw["defaultModel"], _ = json.Marshal(modelDetails.ID)
	if err := writeJSON(settingsPath, settingsRaw); err != nil {
		return fmt.Errorf("settings.json: %w", err)
	}

	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// pi agent config types

type provider struct {
	BaseURL    string  `json:"baseUrl"`
	API        string  `json:"api"`
	APIKey     string  `json:"apiKey"`
	AuthHeader bool    `json:"authHeader"`
	Compat     compat  `json:"compat"`
	Models     []model `json:"models"`
}

type compat struct {
	SupportsDeveloperRole   bool   `json:"supportsDeveloperRole"`
	SupportsReasoningEffort bool   `json:"supportsReasoningEffort"`
	MaxTokensField          string `json:"maxTokensField"`
}

type model struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Reasoning     bool     `json:"reasoning"`
	Input         []string `json:"input"`
	ContextWindow int      `json:"contextWindow"`
	Cost          cost     `json:"cost"`
}
