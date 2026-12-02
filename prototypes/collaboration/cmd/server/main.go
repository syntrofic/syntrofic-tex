package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Deln0r/ygo/server"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8091", "loopback address")
	assets := flag.String("assets", "dist", "compiled browser assets")
	flag.Parse()

	host, _, err := net.SplitHostPort(*addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		log.Fatal("the collaboration prototype requires a loopback address")
	}
	for _, name := range []string{"index.html", "app.js", "collaboration.wasm", "wasm_exec.js"} {
		if _, err := os.Stat(filepath.Join(*assets, name)); err != nil {
			log.Fatalf("run npm run build before starting the server: %v", err)
		}
	}

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	collab := server.New(server.Options{})
	mux := http.NewServeMux()
	mux.Handle("/ws/", collab.Handler())
	mux.Handle("/", http.FileServer(http.Dir(*assets)))
	httpServer := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 1)
	go func() { errs <- httpServer.Serve(listener) }()
	log.Printf("collaboration test fixture: http://%s", listener.Addr())
	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := collab.Close(shutdown); err != nil {
			log.Printf("close collaboration server: %v", err)
		}
		if err := httpServer.Shutdown(shutdown); err != nil {
			log.Printf("close HTTP server: %v", err)
		}
	}
}
