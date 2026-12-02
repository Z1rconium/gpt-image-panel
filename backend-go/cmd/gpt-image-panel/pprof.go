package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"strings"
	"time"
)

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func startLoopbackPprofServer(addr string, logger *slog.Logger) *http.Server {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil
	}
	if !isLoopbackListenAddr(addr) {
		if logger != nil {
			logger.Warn("Ignoring non-loopback GO_PPROF_ADDR for security", slog.String("addr", addr))
		}
		return nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if logger != nil {
			logger.Warn("Failed to bind GO_PPROF_ADDR", slog.String("addr", addr), slog.String("error", err.Error()))
		}
		return nil
	}

	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	if logger != nil {
		logger.Info("Loopback pprof profiling server listening", slog.String("addr", srv.Addr))
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && logger != nil {
			logger.Warn("Loopback pprof server stopped with error", slog.String("error", err.Error()))
		}
	}()
	return srv
}
