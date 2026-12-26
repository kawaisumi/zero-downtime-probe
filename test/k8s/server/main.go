// Command server is the demo service for the rolling update test. By default it
// dies on SIGTERM like many real services. With GRACEFUL=1 it drains first. With
// STUBBORN=1 it ignores SIGTERM, and serves on until it is killed.
package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	var draining atomic.Bool
	srv := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(20 * time.Millisecond) // some work, so that requests are in flight
		if draining.Load() {
			w.Header().Set("Connection", "close")
		}
		io.WriteString(w, "ok")
	})}
	if os.Getenv("STUBBORN") == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	if os.Getenv("GRACEFUL") != "1" {
		log.Fatal(srv.ListenAndServe())
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	go func() { log.Print(srv.ListenAndServe()) }()
	<-ctx.Done()
	// Ask clients to move their connections before closing the idle ones.
	draining.Store(true)
	time.Sleep(3 * time.Second)
	if err := srv.Shutdown(context.Background()); err != nil {
		log.Fatal(err)
	}
}
