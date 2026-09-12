package main

// Docker sandbox mode: --docker runs the whole chuckpi flow inside a
// throwaway Linux container whose egress is firewalled to the chuck
// endpoint only (see entrypoint.sh). Inputs are copied in (never
// mounted), outputs and pi session history land in a per-run directory
// under ~/.chuckpi/runs/.

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
)

const (
	dockerImageName   = "chuckpi"
	dockerDaemonWait  = 2 * time.Minute
	containerHome     = "/home/agent"
	containerWorkdir  = "/workspace"
	containerSessions = containerHome + "/.pi/agent/sessions"
)

var tagSafe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}

// runDocker never returns: it execs `docker run` or exits on error.
func runDocker(remaining []string) {
	if os.Getenv("LLM_API_KEY") == "" {
		fatal("error: LLM_API_KEY not set")
	}

	docker, err := findDocker()
	if err != nil {
		fatal("error: %v", err)
	}
	ensureDockerDaemon(docker)

	tag := dockerImageName + ":pi-" + tagSafe.ReplaceAllString(hostPiVersion(), "_")
	if dockerRebuild || !imageExists(docker, tag) {
		if err := buildImage(docker, tag); err != nil {
			fatal("error: %v", err)
		}
	}

	host, port, err := allowedEndpoint(baseURL)
	if err != nil {
		fatal("error: cannot parse base url %q: %v", baseURL, err)
	}
	ip, err := resolveIPv4(host)
	if err != nil {
		fatal("error: %v", err)
	}

	runDir, ws, sess, err := makeRunDir()
	if err != nil {
		fatal("error: %v", err)
	}

	mountNames, mountArgs, err := prepareMounts(ws, mountPaths)
	if err != nil {
		fatal("error: %v", err)
	}
	for _, p := range copyPaths {
		if _, err := copyIntoWorkspace(ws, p); err != nil {
			fatal("error: --copy %s: %v", p, err)
		}
	}
	args := rewriteAttachments(ws, remaining)

	fmt.Printf("sandbox run: %s\n", runDir)
	fmt.Printf("  workspace → %s (outputs appear here)\n", containerWorkdir)
	fmt.Printf("  egress    → %s (%s:%s) only\n", host, ip, port)

	// Give the sandbox a disposable copy of the host pi config (the
	// entrypoint copies it out of this read-only mount).
	var piConfigArgs []string
	if home, err := os.UserHomeDir(); err == nil {
		hostPi := filepath.Join(home, ".pi")
		if info, err := os.Stat(hostPi); err == nil && info.IsDir() {
			piConfigArgs = []string{"-v", hostPi + ":/host-pi:ro"}
			fmt.Printf("  pi config → copy of ~/.pi (auth.json, bin, host sessions excluded)\n")
		}
	}

	dockerArgs := []string{"docker", "run", "--rm", "-i", "--init",
		"--name", "chuckpi-" + filepath.Base(runDir),
		"--cap-add=NET_ADMIN",
		"--security-opt", "no-new-privileges:true",
		"-e", "LLM_API_KEY",
		"-e", "CHUCKPI_SHELL",
		"-e", "CHUCKPI_ALLOW_IP=" + ip,
		"-e", "CHUCKPI_ALLOW_PORT=" + port,
		"-e", "CHUCKPI_MOUNT_NAMES=" + strings.Join(mountNames, ":"),
		"-v", ws + ":" + containerWorkdir,
		"-v", sess + ":" + containerSessions,
		"-w", containerWorkdir,
	}
	if braveUnsafe {
		// brave-search needs to resolve and reach arbitrary web hosts, so
		// swap the single-endpoint DNS/egress lockdown for general web
		// access (see entrypoint.sh CHUCKPI_ALLOW_WEB). Filesystem
		// isolation (mounts/copies) is unaffected.
		dockerArgs = append(dockerArgs, "-e", "CHUCKPI_ALLOW_WEB=1",
			"-e", "BRAVE_API_KEY", "-e", "BRAVE_API_KEY_PAID", "-e", "BRAVE_API_KEY_AI_GROUNDING")
		fmt.Println("  egress    → chuck + general web (brave-search unsafe mode)")
	} else {
		dockerArgs = append(dockerArgs, "--dns", "127.0.0.1")
	}
	dockerArgs = append(dockerArgs, mountArgs...)
	dockerArgs = append(dockerArgs, piConfigArgs...)
	if net.ParseIP(host) == nil {
		dockerArgs = append(dockerArgs, "--add-host", host+":"+ip)
	}
	if isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd()) {
		dockerArgs = append(dockerArgs, "-t")
	}
	dockerArgs = append(dockerArgs, tag, "--base-url", baseURL)
	if modelID != "" {
		dockerArgs = append(dockerArgs, "--model", modelID)
	}
	if braveUnsafe {
		dockerArgs = append(dockerArgs, "--brave-search-unsafe")
	}
	if noWake {
		// --no-wake was stripped from `remaining` by the flag parser, so
		// re-add it explicitly for the in-container chuckpi run.
		dockerArgs = append(dockerArgs, "--no-wake")
	}
	dockerArgs = append(dockerArgs, args...)

	if err := syscall.Exec(docker, dockerArgs, os.Environ()); err != nil {
		fatal("failed to exec docker: %v", err)
	}
}

// findDocker locates the docker CLI, falling back to Docker Desktop's
// install locations when it is not on PATH.
func findDocker() (string, error) {
	if p, err := exec.LookPath("docker"); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".docker", "bin", "docker"),
		"/Applications/Docker.app/Contents/Resources/bin/docker",
		"/usr/local/bin/docker",
	} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("docker CLI not found — is Docker Desktop installed?")
}

func daemonUp(docker string) bool {
	return exec.Command(docker, "info").Run() == nil
}

func ensureDockerDaemon(docker string) {
	if daemonUp(docker) {
		return
	}
	fmt.Println("docker daemon is not running — starting Docker Desktop...")
	if err := exec.Command("open", "-g", "-a", "Docker").Run(); err != nil {
		fatal("failed to launch Docker Desktop: %v", err)
	}
	ready := spinUntil("Waiting for docker daemon...", dockerDaemonWait, func() bool {
		return daemonUp(docker)
	})
	if !ready {
		fatal("timed out waiting for docker daemon")
	}
}

// hostPiVersion returns the host's pi version, used to tag the image so
// it is rebuilt automatically when pi is upgraded on the host.
func hostPiVersion() string {
	out, err := exec.Command("pi", "--version").Output()
	if err != nil {
		return "latest"
	}
	v := strings.TrimSpace(string(out))
	if v == "" {
		return "latest"
	}
	return v
}

func imageExists(docker, tag string) bool {
	return exec.Command(docker, "image", "inspect", tag).Run() == nil
}

// buildImage builds the sandbox image from the chuckpi repo (Dockerfile
// lives alongside this source). Override the repo location with
// CHUCKPI_REPO if it is not checked out at ~/code/chuckpi.
func buildImage(docker, tag string) error {
	repo := os.Getenv("CHUCKPI_REPO")
	if repo == "" {
		home, _ := os.UserHomeDir()
		repo = filepath.Join(home, "code", "chuckpi")
	}
	if _, err := os.Stat(filepath.Join(repo, "Dockerfile")); err != nil {
		return fmt.Errorf("no Dockerfile in %s (set CHUCKPI_REPO to the chuckpi checkout)", repo)
	}
	piVersion := hostPiVersion()
	fmt.Printf("building %s (pi %s) from %s...\n", tag, piVersion, repo)
	cmd := exec.Command(docker, "build",
		"-t", tag,
		"--build-arg", "PI_VERSION="+piVersion,
		repo)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// allowedEndpoint extracts the host and port the sandbox is allowed to
// reach from the base URL.
func allowedEndpoint(rawURL string) (host, port string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", err
	}
	host = u.Hostname()
	if host == "" {
		return "", "", fmt.Errorf("no host in url")
	}
	port = u.Port()
	if port == "" {
		if u.Scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	}
	return host, port, nil
}

// resolveIPv4 resolves host to a single IPv4 address on the host side,
// so the container needs no DNS at all.
func resolveIPv4(host string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "", fmt.Errorf("%s is IPv6 — sandbox firewall only supports IPv4", host)
		}
		return host, nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", host, err)
	}
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), nil
		}
	}
	return "", fmt.Errorf("%s has no IPv4 address", host)
}

// makeRunDir creates ~/.chuckpi/runs/<timestamp>/{workspace,sessions}.
func makeRunDir() (runDir, ws, sess string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", "", err
	}
	root := filepath.Join(home, ".chuckpi", "runs")
	if err := os.MkdirAll(root, 0755); err != nil {
		return "", "", "", err
	}
	name := time.Now().Format("20060102-150405")
	runDir = filepath.Join(root, name)
	for n := 2; ; n++ {
		if err := os.Mkdir(runDir, 0755); err == nil {
			break
		} else if !os.IsExist(err) {
			return "", "", "", err
		}
		runDir = filepath.Join(root, fmt.Sprintf("%s-%d", name, n))
	}
	ws = filepath.Join(runDir, "workspace")
	sess = filepath.Join(runDir, "sessions")
	if err := os.Mkdir(ws, 0755); err != nil {
		return "", "", "", err
	}
	if err := os.Mkdir(sess, 0755); err != nil {
		return "", "", "", err
	}
	return runDir, ws, sess, nil
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}

// prepareMounts validates each --mount directory and returns the mount
// basenames plus the docker -v arguments. The agent gets read-write,
// in-place access to these directories and nothing outside them; a
// placeholder dir is created in the run workspace so name collisions
// with --copy fail fast.
func prepareMounts(ws string, paths []string) (names, args []string, err error) {
	for _, p := range paths {
		abs, err := filepath.Abs(expandHome(p))
		if err != nil {
			return nil, nil, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, nil, fmt.Errorf("--mount %s: %w", p, err)
		}
		if !info.IsDir() {
			return nil, nil, fmt.Errorf("--mount %s: not a directory (use --copy for files)", p)
		}
		base := filepath.Base(abs)
		if err := os.Mkdir(filepath.Join(ws, base), 0755); err != nil {
			return nil, nil, fmt.Errorf("--mount %s: duplicate name %q in workspace", p, base)
		}
		names = append(names, base)
		args = append(args, "-v", abs+":"+containerWorkdir+"/"+base)
		fmt.Printf("  mounted   → %s/%s (read-write, in place: %s)\n", containerWorkdir, base, abs)
	}
	return names, args, nil
}

// copyIntoWorkspace copies a file or directory into the run workspace
// and returns the name it got inside the container workdir.
func copyIntoWorkspace(ws, src string) (string, error) {
	abs, err := filepath.Abs(expandHome(src))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		return "", err
	}
	base := filepath.Base(abs)
	dst := filepath.Join(ws, base)
	if _, err := os.Stat(dst); err == nil {
		return "", fmt.Errorf("%q already exists in workspace (duplicate name)", base)
	}
	if out, err := exec.Command("cp", "-Rp", abs, dst).CombinedOutput(); err != nil {
		return "", fmt.Errorf("cp: %v: %s", err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("  copied    → %s/%s\n", containerWorkdir, base)
	return base, nil
}

// rewriteAttachments copies @file arguments into the workspace and
// rewrites them relative to the container workdir, so attachments keep
// working in docker mode.
func rewriteAttachments(ws string, args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = arg
		if !strings.HasPrefix(arg, "@") || len(arg) == 1 {
			continue
		}
		base, err := copyIntoWorkspace(ws, arg[1:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: attachment %s not copied (%v), passing through\n", arg, err)
			continue
		}
		out[i] = "@" + base
	}
	return out
}
