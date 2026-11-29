// Command cloudferry is a self-hosted migration assistant: it moves files from
// cloud storage into a folder on the server using rclone as the transfer
// engine, while keeping the engine's shell-equivalent API away from the browser.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"cloudferry/internal/health"
	"cloudferry/internal/httpapi"
	"cloudferry/internal/jobs"
	"cloudferry/internal/rc"
	"cloudferry/internal/store"
)

// version is a variable, not a constant, so release builds can set it with
// -ldflags "-X main.version=<tag>". "dev" marks a local build that did not go
// through the release pipeline instead of claiming an old release version.
var version = "dev"

func main() {
	listen := flag.String("listen", envOr("LISTEN_ADDR", "0.0.0.0:3000"), "HTTP listen address")
	dataDir := flag.String("data", envOr("DATA_DIR", "/data"), "directory for state.json")
	socket := flag.String("rc-socket", envOr("RC_SOCKET", "/run/rclone/rclone.sock"), "rclone rc unix socket")
	rcUser := flag.String("rc-user", os.Getenv("RC_USER"), "rclone rc basic auth user")
	rcPass := flag.String("rc-pass", os.Getenv("RC_PASS"), "rclone rc basic auth password")
	downloads := flag.String("downloads", envOr("DOWNLOADS_DIR", "/downloads"), "default destination folder")
	destRoots := flag.String("dest-roots", envOr("DEST_ROOTS", ""), "comma separated allowed destination roots (default: downloads)")
	createMissingRoots := flag.Bool("create-missing-roots", envBool("CF_CREATE_MISSING_ROOTS"), "create missing DOWNLOADS_DIR and DEST_ROOTS entries (default: fail closed)")
	spawn := flag.Bool("spawn-rclone", os.Getenv("SPAWN_RCLONE") == "true", "start rclone rcd as a child process")
	configPath := flag.String("rclone-config", envOr("RCLONE_CONFIG", "/config/rclone.conf"), "rclone config path (used with --spawn-rclone)")
	basicUser := flag.String("basic-user", os.Getenv("CF_BASIC_USER"), "optional HTTP basic auth user")
	basicPass := flag.String("basic-pass", os.Getenv("CF_BASIC_PASS"), "optional HTTP basic auth password")
	// The app's own Yandex OAuth app. Env only, not flags: a secret in argv is
	// visible to every local process.
	yandexClientID := envEither("CF_YANDEX_CLIENT_ID", "YANDEX_CLIENT_ID")
	yandexClientSecret := envEither("CF_YANDEX_CLIENT_SECRET", "YANDEX_CLIENT_SECRET")
	transfers := flag.Int("transfers", envInt("CLOUDFERRY_TRANSFERS", 8), "rclone --transfers default")
	checkers := flag.Int("checkers", envInt("CLOUDFERRY_CHECKERS", 16), "rclone --checkers default")
	tpsLimit := flag.Int("tpslimit", envInt("CLOUDFERRY_TPSLIMIT", 20), "rclone --tpslimit default (Yandex API allows 40 rps)")
	healthcheck := flag.Bool("healthcheck", false, "probe the local HTTP server and exit 0 when healthy (used by Docker HEALTHCHECK)")
	flag.Parse()

	if *healthcheck {
		os.Exit(runHealthcheck(healthcheckTarget(*listen), *basicUser, *basicPass))
	}
	if err := requireBasicAuth(*spawn, *basicUser, *basicPass); err != nil {
		log.Fatalf("auth: %v", err)
	}

	logYandexAppCredentials(yandexClientID, yandexClientSecret)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	destinations, err := resolveDestinationRoots(*downloads, *destRoots, *createMissingRoots)
	if err != nil {
		log.Fatalf("roots: %v", err)
	}

	if *spawn {
		cleanup, err := spawnRclone(*socket, *configPath, *rcUser, *rcPass)
		if err != nil {
			log.Fatalf("spawn rclone: %v", err)
		}
		defer cleanup()
	}

	st, err := store.Open(*dataDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}

	client := rc.NewClient(*socket, *rcUser, *rcPass)
	manager := jobs.NewManager(st, client, jobs.Options{
		Transfers: *transfers,
		Checkers:  *checkers,
		TpsLimit:  *tpsLimit,
		PollEvery: 2 * time.Second,
	})
	if err := manager.Recover(); err != nil {
		log.Printf("recover jobs: %v", err)
	}
	go manager.Run(ctx)

	checker := health.New(st, client, 30*time.Minute)
	go checker.Run(ctx)

	api, err := httpapi.New(httpapi.Config{
		Store:     st,
		Rclone:    client,
		Jobs:      manager,
		Downloads: destinations.Downloads,
		DestRoots: destinations.Roots,
		Version:   version,
		BasicUser: *basicUser,
		BasicPass: *basicPass,
		// Own OAuth app credentials make the device flow ask only for the code.
		YandexClientID:        yandexClientID,
		YandexClientSecret:    yandexClientSecret,
		YandexCredentialsPath: filepath.Join(*dataDir, "private", "yandex-oauth.json"),
	})
	if err != nil {
		log.Fatalf("init http api: %v", err)
	}

	server := &http.Server{
		Addr:              *listen,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("cloudferry %s listening on %s (rc socket %s)", version, *listen, *socket)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown: %v", err)
	}
}

// spawnRclone runs `rclone rcd` as a child process. It is meant for local
// development and for single-container installs; in Umbrel the engine runs as
// its own compose service.
func spawnRclone(socket, configPath, user, pass string) (func(), error) {
	args := []string{
		"rcd",
		"--rc-addr", "unix://" + socket,
		"--config", configPath,
		"--rc-job-expire-duration", "24h",
		"--max-stats-groups", "100",
	}
	if user != "" {
		args = append(args, "--rc-user", user, "--rc-pass", pass)
	}
	cmd := exec.Command("rclone", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			if err := cmd.Process.Kill(); err != nil {
				log.Printf("spawn rclone: kill: %v", err)
			}
			return nil, errors.New("rclone did not create the rc socket in time")
		}
		time.Sleep(200 * time.Millisecond)
	}

	return func() {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			log.Printf("spawn rclone: signal: %v", err)
		}
		done := make(chan struct{})
		go func() {
			if err := cmd.Wait(); err != nil {
				log.Printf("spawn rclone: exit: %v", err)
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			if err := cmd.Process.Kill(); err != nil {
				log.Printf("spawn rclone: kill: %v", err)
			}
		}
	}, nil
}

// requireBasicAuth stops a standalone process that would listen on the network
// without a password. Umbrel is authenticated by app_proxy and does not set
// CF_REQUIRE_BASIC or --spawn-rclone, so an empty pair stays allowed there.
// One of the two values without the other is a misconfiguration in either mode.
func requireBasicAuth(spawn bool, user, pass string) error {
	user = strings.TrimSpace(user)
	standalone := spawn || os.Getenv("CF_REQUIRE_BASIC") == "true"
	if standalone && (user == "" || pass == "") {
		return errors.New("standalone: задайте CF_BASIC_USER и CF_BASIC_PASS, иначе интерфейс открыт в сети")
	}
	if (user == "") != (pass == "") {
		return errors.New("CF_BASIC_USER и CF_BASIC_PASS задаются вместе")
	}
	return nil
}

// logYandexAppCredentials reports whether the app's own Yandex OAuth app is
// configured. Only the public client id is logged, never the secret.
func logYandexAppCredentials(clientID, clientSecret string) {
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	switch {
	case clientID != "" && clientSecret != "":
		log.Printf("yandex oauth: own app credentials configured (client id %s)", clientID)
	case clientID != "" || clientSecret != "":
		log.Print("yandex oauth: own app credentials need both client id and secret, ignoring them")
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envEither returns the first non-empty value among keys, so the new CF_* name
// works alongside the historical YANDEX_* one.
func envEither(keys ...string) string {
	for _, key := range keys {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}

func envInt(key string, fallback int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func envBool(key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && v
}
