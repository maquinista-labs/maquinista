// Command maquinista-router is the UI slice's thin edge (ADR-0019).
//
// v0 is intentionally empty except for health checks. It owns no database
// credentials and no business logic; MAQ-86 adds operator-session auth,
// rate limiting, and the REST/SSE reverse proxy to the gateway. Keeping the
// process bootable now gives the CI gate and the k8s Service a real artifact
// to build, deploy, and probe before the proxy lands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const defaultAddr = ":8080"

func main() {
	addr := os.Getenv("MAQUINISTA_ROUTER_ADDR")
	if addr == "" {
		addr = defaultAddr
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           newHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("maquinista-router: graceful shutdown: %v", err)
		}
	}()

	log.Printf("maquinista-router: listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("maquinista-router: listen: %v", err)
	}
	<-shutdownDone
}

func newHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", writeHealth)
	mux.HandleFunc("GET /healthz", writeHealth)
	return mux
}

func writeHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status": "ok",
		"slice":  "maquinista-router",
	})
}
