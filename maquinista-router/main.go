// Command maquinista-router is the UI slice's thin edge (ADR-0019/ADR-0020).
//
// It owns operator-session auth and rate limiting, then proxies REST and SSE
// to the gateway (ROUTER_UPSTREAM_URL). It holds zero DB credentials and no
// business logic: moving the engine or the gateway's public hostname does not
// touch this process, and this process does not touch Postgres.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	cfg, err := LoadConfig()
	if err != nil {
		log.Fatalf("maquinista-router: config: %v", err)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           newHandler(cfg),
		ReadHeaderTimeout: 5 * time.Second,
		// No WriteTimeout: an SSE response lives as long as the browser tab.
	}

	// The watchdog is the only background loop; it dies with the process on
	// shutdown. It is disabled unless a complete Telegram target is set.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if cfg.EngineWatch.Enabled() {
		watchdog := newEngineWatchdog(cfg.EngineWatch)
		go watchdog.Run(ctx)
		log.Printf("maquinista-router: engine watchdog started target=%s interval=%s failures=%d",
			cfg.EngineWatch.URL, cfg.EngineWatch.Interval, cfg.EngineWatch.Failures)
	} else {
		log.Printf("maquinista-router: engine watchdog disabled (ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN/CHAT_ID unset)")
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("maquinista-router: graceful shutdown: %v", err)
		}
	}()

	log.Printf("maquinista-router: listening on %s (auth=%s upstream=%s)", cfg.Listen, cfg.AuthMode, cfg.Upstream.Redacted())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("maquinista-router: listen: %v", err)
	}
	<-shutdownDone
}
