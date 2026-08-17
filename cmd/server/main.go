// Command flooddispatch runs the flood-season emergency allocation and
// post-disaster disinfection scheduling HTTP service.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	// Embed timezone data so the scratch runtime image supports Asia/Shanghai
	// and other IANA zones without a system tzdata package.
	_ "time/tzdata"

	"flooddispatch/internal/api"
	"flooddispatch/internal/app"
)

// fileConfig mirrors config.json.
type fileConfig struct {
	ListenAddr              string `json:"listen_addr"`
	DataFile                string `json:"data_file"`
	SnapshotIntervalSeconds int    `json:"snapshot_interval_seconds"`
	EpidemicIntervalSeconds int    `json:"epidemic_interval_seconds"`
	TransportTaskTimeout    string `json:"transport_task_timeout"`
	DisinfectionTaskTimeout string `json:"disinfection_task_timeout"`
}

func defaults() fileConfig {
	return fileConfig{
		ListenAddr:              ":52160",
		DataFile:                "/data/state.json",
		SnapshotIntervalSeconds: 15,
		EpidemicIntervalSeconds: 30,
		TransportTaskTimeout:    "10m",
		DisinfectionTaskTimeout: "5m",
	}
}

func loadConfig(path string) fileConfig {
	cfg := defaults()
	if path == "" {
		path = "config.json"
	}
	if buf, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(buf, &cfg); err != nil {
			log.Printf("warning: parsing %s: %v (using defaults where unset)", path, err)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("warning: reading %s: %v", path, err)
	}
	// Environment overrides.
	if v := os.Getenv("FLOOD_LISTEN_ADDR"); v != "" {
		cfg.ListenAddr = v
	}
	if v := os.Getenv("FLOOD_DATA_FILE"); v != "" {
		cfg.DataFile = v
	}
	if v := os.Getenv("FLOOD_SNAPSHOT_INTERVAL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.SnapshotIntervalSeconds = n
		}
	}
	if v := os.Getenv("FLOOD_EPIDEMIC_INTERVAL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.EpidemicIntervalSeconds = n
		}
	}
	if v := os.Getenv("FLOOD_TRANSPORT_TASK_TIMEOUT"); v != "" {
		cfg.TransportTaskTimeout = v
	}
	if v := os.Getenv("FLOOD_DISINFECTION_TASK_TIMEOUT"); v != "" {
		cfg.DisinfectionTaskTimeout = v
	}
	return cfg
}

func parseDuration(s string, fallback time.Duration) time.Duration {
	if s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		log.Printf("warning: invalid duration %q: %v (using fallback)", s, fallback)
		return fallback
	}
	return d
}

func main() {
	cfg := loadConfig(os.Getenv("FLOOD_CONFIG"))

	transportTimeout := parseDuration(cfg.TransportTaskTimeout, 10*time.Minute)
	disinfectionTimeout := parseDuration(cfg.DisinfectionTaskTimeout, 5*time.Minute)

	a, err := app.New(app.Config{
		ListenAddr:              cfg.ListenAddr,
		DataFile:                cfg.DataFile,
		SnapshotIntervalSeconds: cfg.SnapshotIntervalSeconds,
		EpidemicIntervalSeconds: cfg.EpidemicIntervalSeconds,
		TransportTaskTimeout:    transportTimeout,
		DisinfectionTaskTimeout: disinfectionTimeout,
	})
	if err != nil {
		log.Fatalf("failed to initialize application: %v", err)
	}

	// Start background tasks.
	a.Scheduler().Start()
	stopSnapshot := make(chan struct{})
	go a.Store().SnapshotLoop(stopSnapshot, time.Duration(cfg.SnapshotIntervalSeconds)*time.Second)

	// Re-process pending needs shortly after startup in case state was
	// recovered with newly available inventory.
	go func() {
		time.Sleep(2 * time.Second)
		a.Allocator().ProcessPending()
	}()

	router := api.NewRouter(a)
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Graceful shutdown on SIGINT/SIGTERM.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("shutdown signal received, draining...")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		a.Scheduler().Stop()
		close(stopSnapshot)
	}()

	log.Printf("flooddispatch listening on %s (data=%s)", cfg.ListenAddr, cfg.DataFile)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
	log.Println("server stopped")
}
