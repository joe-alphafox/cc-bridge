package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	portFlag := flag.String("port", "", "Server port (default: 8321, env CC_BRIDGE_PORT)")
	hostFlag := flag.String("host", "", "Bind address (default: 127.0.0.1, env CC_BRIDGE_HOST)")
	apiKeyFlag := flag.String("api-key", "", "Require this key in x-api-key or Authorization: Bearer (env CC_BRIDGE_API_KEY)")
	allowNoAuthFlag := flag.Bool("allow-unauthenticated", false, "Allow binding a non-loopback address without an API key (env CC_BRIDGE_ALLOW_UNAUTHENTICATED=true)")
	maxConcFlag := flag.Int("max-concurrency", 0, "Maximum concurrent Claude CLI processes (default: 8, env CC_BRIDGE_MAX_CONCURRENCY)")
	sandboxFlag := flag.String("sandbox", "", "Run each Claude CLI process in a sandbox: bwrap (bubblewrap, Linux) or off (default: bwrap on Linux, off elsewhere; env CC_BRIDGE_SANDBOX)")
	backendFlag := flag.String("backend", "", "How to run Claude Code: cli (default; the Claude CLI) or sdk (the Claude Agent SDK); both use the machine's subscription login (env CC_BRIDGE_BACKEND)")
	systemPromptFlag := flag.String("system-prompt", "", "SDK backend: claude_code (default; Claude Code's own prompt plus a generic client prompt, but a client's Claude Code prompt is used once) or client (only the client's; env CC_BRIDGE_SYSTEM_PROMPT)")
	checkFlag := flag.Bool("check", false, "Check that the Claude CLI runs (in the sandbox, if enabled), print the result and exit")
	versionFlag := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *versionFlag {
		fmt.Printf("CC Bridge %s\n", Version)
		os.Exit(0)
	}

	port := firstNonEmpty(*portFlag, os.Getenv("CC_BRIDGE_PORT"), "8321")
	host := firstNonEmpty(*hostFlag, os.Getenv("CC_BRIDGE_HOST"), "127.0.0.1")
	apiKey := firstNonEmpty(*apiKeyFlag, os.Getenv("CC_BRIDGE_API_KEY"))
	allowNoAuth := *allowNoAuthFlag || os.Getenv("CC_BRIDGE_ALLOW_UNAUTHENTICATED") == "true"

	maxConc := *maxConcFlag
	if maxConc <= 0 {
		maxConc, _ = strconv.Atoi(os.Getenv("CC_BRIDGE_MAX_CONCURRENCY"))
	}
	if maxConc <= 0 {
		maxConc = 8 // Claude Code sends parallel requests (subagents, side queries)
	}

	if apiKey == "" && !isLoopbackHost(host) {
		if !allowNoAuth {
			log.Fatalf("Refusing to listen on %s without an API key: anyone who can reach this port could use your Claude account. "+
				"Set --api-key / CC_BRIDGE_API_KEY, bind to 127.0.0.1, or pass --allow-unauthenticated if you really mean it.", host)
		}
		log.Printf("WARNING: listening on %s without authentication", host)
	}

	instanceDir, workDir, sessionDir, err := instanceDirs(instanceBase())
	if err != nil {
		log.Fatalf("Cannot create temp directories: %v", err)
	}
	defer removeInstance(instanceDir)

	backend := firstNonEmpty(*backendFlag, os.Getenv("CC_BRIDGE_BACKEND"), backendCLI)
	systemPrompt := firstNonEmpty(*systemPromptFlag, os.Getenv("CC_BRIDGE_SYSTEM_PROMPT"))
	// Both backends run the machine's Claude Code CLI (never the copy bundled
	// with the Agent SDK, as Cindy too): CLAUDE_CLI_PATH, PATH, then the
	// usual install directories.
	cliPath, err := resolveClaudeCLI(os.Getenv("CLAUDE_CLI_PATH"))
	if err != nil {
		removeInstance(instanceDir)
		log.Fatal(err)
	}
	sdk, err := sdkFromEnv(backend, systemPrompt, cliPath)
	if err != nil {
		removeInstance(instanceDir)
		log.Fatal(err)
	}
	defer sdk.stop()

	var sb *sandbox
	mode := sandboxMode(*sandboxFlag, os.Getenv("CC_BRIDGE_SANDBOX"), runtime.GOOS)
	switch mode {
	case "bwrap":
		if sb, err = newSandbox(instanceDir, sessionDir); err != nil {
			removeInstance(instanceDir)
			log.Fatalf("Sandbox bwrap unavailable: %v (CC_BRIDGE_SANDBOX=off runs the CLI without a sandbox)", err)
		}
	case "off":
	default:
		removeInstance(instanceDir)
		log.Fatalf("Unknown sandbox mode %q (use bwrap or off)", mode)
	}
	if sdk != nil {
		sdk.Sandbox = sb
	}
	if mode == "bwrap" {
		version, perr := sb.probe(cliPath)
		if perr != nil {
			removeInstance(instanceDir)
			log.Fatalf("Sandbox bwrap unavailable: %v (CC_BRIDGE_SANDBOX=off runs the CLI without a sandbox)", perr)
		}
		log.Printf("Sandbox: bwrap (CLI %s, working directory %s)", version, sandboxWorkDir)
	}
	if *checkFlag {
		if sdk != nil {
			if _, cerr := sdk.host(); cerr != nil {
				removeInstance(instanceDir)
				log.Fatalf("The Agent SDK does not run: %v", cerr)
			}
			sdk.stop()
		} else if mode == "off" {
			out, cerr := exec.Command(cliPath, "--version").CombinedOutput()
			if cerr != nil {
				removeInstance(instanceDir)
				log.Fatalf("Claude CLI (%s) does not run: %v: %s", cliPath, cerr, strings.TrimSpace(string(out)))
			}
			log.Printf("Sandbox: off (CLI %s)", strings.TrimSpace(string(out)))
		}
		removeInstance(instanceDir)
		fmt.Println("OK")
		os.Exit(0)
	}

	projectsDir := cliProjectsDir(sb)
	srv := newServer(Config{
		CLIPath:        cliPath,
		CLITimeout:     getEnvDuration("CLAUDE_CLI_TIMEOUT", 0),
		WorkDir:        workDir,
		MaxConcurrency: maxConc,
		APIKey:         apiKey,
		ModelMode:      getEnvOrDefault("CC_BRIDGE_MODEL_MODE", "passthrough"),
		ModelsTTL:      getEnvDuration("CC_BRIDGE_MODELS_TTL", 10*time.Minute),
		SessionDir:     sessionDir,
		ToolMode:       getEnvOrDefault("CC_BRIDGE_TOOL_MODE", "native"),
		QueueTimeout:   getEnvDuration("CC_BRIDGE_QUEUE_TIMEOUT", 60*time.Second),
		SilenceTimeout: getEnvDuration("CC_BRIDGE_SILENCE_TIMEOUT", 2*time.Minute),
		EnvKeep:        strings.Split(os.Getenv("CC_BRIDGE_CLI_ENV_KEEP"), ","),
		CacheTTL:       cacheTTL(getEnvOrDefault("CC_BRIDGE_CACHE_TTL", "1h")),
		Trace:          os.Getenv("CC_BRIDGE_TRACE") == "true",
		Sandbox:        sb,
		ParkMax:        getEnvInt("CC_BRIDGE_PARK_MAX", 8),
		ParkTTL:        getEnvDuration("CC_BRIDGE_PARK_TTL", 10*time.Minute),
		TranscriptMax:  getEnvInt("CC_BRIDGE_TRANSCRIPT_MAX", 64),
		TranscriptTTL:  getEnvDuration("CC_BRIDGE_TRANSCRIPT_TTL", time.Hour),
		ProjectsDir:    projectsDir,
		SDK:            sdk,
		ResidentMax:    getEnvInt("CC_BRIDGE_RESIDENT_MAX", 16),
		ResidentTTL:    getEnvDuration("CC_BRIDGE_RESIDENT_TTL", 30*time.Minute),
	})

	checkCtx, stopChecks := context.WithCancel(context.Background())
	defer stopChecks()
	go srv.selfCheckLoop(checkCtx, getEnvDuration("CC_BRIDGE_SELFCHECK_INTERVAL", time.Hour))

	addr := net.JoinHostPort(host, port)
	server := &http.Server{
		Addr:              addr,
		Handler:           loggingMiddleware(srv.routes()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute, // large base64 image/PDF bodies
		IdleTimeout:       60 * time.Second,
		// No WriteTimeout: long generations and streams are bounded by
		// CLAUDE_CLI_TIMEOUT and by the client's own connection instead.
	}

	done := make(chan struct{})
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-quit
		log.Printf("Server is shutting down (waiting for %d running requests)...", len(srv.sem))
		ctx, cancel := context.WithTimeout(context.Background(), getEnvDuration("CC_BRIDGE_SHUTDOWN_TIMEOUT", 2*time.Minute))
		defer cancel()
		server.SetKeepAlivesEnabled(false)
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("Could not gracefully shutdown: %v", err)
		}
		srv.parks.closeAll()
		srv.residents.closeAll()
		srv.transcripts.closeAll()
		close(done)
	}()

	log.Printf("CC Bridge %s starting on %s (max concurrency %d, auth %v)", Version, addr, maxConc, apiKey != "")
	log.Printf("Debug mode: %v", debugMode)
	if sdk != nil {
		log.Printf("Backend: Claude Agent SDK, subscription login, entrypoint %s, CLI %s (system prompt: %s)", claudeDesktopEntrypoint, cliPath, sdk.SystemPrompt)
		if srv.residents.enabled() {
			log.Printf("Resident sessions: up to %d wait %v for the next user message", srv.cfg.ResidentMax, srv.residents.ttl)
		} else {
			log.Printf("Resident sessions: off")
		}
	}
	if srv.parks.enabled() {
		log.Printf("Parking: up to %d CLIs wait %v for client tool results", srv.cfg.ParkMax, srv.parks.ttl)
	} else {
		log.Printf("Parking: off")
	}
	if srv.transcripts.enabled() {
		log.Printf("Transcript reuse: up to %d CLI transcripts kept %v for the next request", srv.cfg.TranscriptMax, srv.transcripts.ttl)
	} else {
		log.Printf("Transcript reuse: off")
	}

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		removeInstance(instanceDir)
		log.Fatalf("Server error: %v", err)
	}

	<-done
	log.Println("Server stopped")
}

// sandboxMode is the sandbox to use: the flag, else the environment, else
// bwrap on Linux and off elsewhere.
func sandboxMode(flagVal, envVal, goos string) string {
	if v := firstNonEmpty(flagVal, envVal); v != "" {
		return v
	}
	if goos == "linux" {
		return "bwrap"
	}
	return "off"
}

// cacheTTL validates CC_BRIDGE_CACHE_TTL.
func cacheTTL(v string) string {
	switch v {
	case "1h", "5m", "auto":
		return v
	}
	log.Printf("Ignoring CC_BRIDGE_CACHE_TTL=%q (use 1h, 5m or auto); using 1h", v)
	return "1h"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// getEnvInt reads a non-negative integer, or returns defaultVal.
func getEnvInt(key string, defaultVal int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil && v >= 0 {
		return v
	}
	return defaultVal
}

func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

// isLoopbackHost reports whether host only accepts local connections.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// loggingMiddleware logs incoming requests.
func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		log.Printf("%s %s %d %v", r.Method, r.URL.Path, wrapped.statusCode, time.Since(start))
	})
}

// responseWriter wraps http.ResponseWriter to capture the status code.
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Flush implements http.Flusher for SSE streaming support.
func (rw *responseWriter) Flush() {
	if flusher, ok := rw.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// cliProjectsDir is the host directory where the CLI starts the transcript
// of a new session: in the sandbox, a directory of the bridge; otherwise the
// projects directory of the Claude config directory.
func cliProjectsDir(sb *sandbox) string {
	if sb != nil {
		return sb.projectsDir()
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "projects")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}
