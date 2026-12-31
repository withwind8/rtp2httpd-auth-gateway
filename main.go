package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func envMap() map[string]string {
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

func emitEvent(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	fmt.Println(string(data))
}

func runHealthcheck(cfg *Config) bool {
	host := cfg.ListenHost
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	scheme := "http"
	if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
		scheme = "https"
	}
	client := &http.Client{
		Timeout: 4 * time.Second,
		Transport: &http.Transport{
			Proxy:           nil,
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // local self-signed health probe
		},
	}
	target := fmt.Sprintf("%s://%s:%d/login", scheme, host, cfg.Port)
	resp, err := client.Get(target)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode == http.StatusOK
}

func main() {
	args := os.Args[1:]
	for _, a := range args {
		if a == "--version" {
			fmt.Println("rtp2httpd-auth-gateway " + Version)
			return
		}
	}
	healthcheck := false
	for _, a := range args {
		if a == "--healthcheck" {
			healthcheck = true
		}
	}

	cfg, err := loadConfig(envMap())
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		if healthcheck {
			os.Exit(1)
		}
		os.Exit(2)
	}
	if healthcheck {
		if runHealthcheck(cfg) {
			os.Exit(0)
		}
		os.Exit(1)
	}

	g, err := newGateway(cfg, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "startup error: %v\n", err)
		os.Exit(1)
	}

	server := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       65 * time.Second,
	}
	addr := net.JoinHostPort(cfg.ListenHost, strconv.Itoa(cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "startup error: %v\n", err)
		os.Exit(1)
	}

	var publicBaseURL any
	if cfg.PublicBaseURL != "" {
		publicBaseURL = cfg.PublicBaseURL
	}
	emitEvent(map[string]any{
		"time":          time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"event":         "start",
		"version":       Version,
		"listen":        cfg.ListenHost + ":" + strconv.Itoa(cfg.Port),
		"tls":           cfg.TLSCertFile != "",
		"upstream":      cfg.UpstreamURL,
		"upstreamToken": cfg.UpstreamToken != "",
		"publicBaseUrl": publicBaseURL,
		"tokenParam":    cfg.TokenParam,
	})

	serveErr := make(chan error, 1)
	go func() {
		if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
			server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			serveErr <- server.ServeTLS(ln, cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			serveErr <- server.Serve(ln)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	select {
	case <-sig:
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		g.close()
	case err := <-serveErr:
		g.close()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "startup error: %v\n", err)
			os.Exit(1)
		}
	}
}
