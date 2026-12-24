package main

import (
	"errors"
	"net"
	"net/http"
	"time"

	"go-telegram-forwarder-bot/internal/config"
	"go-telegram-forwarder-bot/internal/service/moderation"
	"go-telegram-forwarder-bot/internal/service/verification"

	"go.uber.org/zap"
)

// HTTPS is terminated at the deployment's reverse proxy. Bind synchronously:
// a misconfigured listener must fail startup, not leave every guest stranded.
func startVerification(cfg *config.Config, engine *moderation.Engine, log *zap.Logger) (*http.Server, error) {
	t := cfg.AntiSpam.Turnstile
	if cfg.AntiSpam.Verification.URL != "" && t.PublicURL != "" {
		return nil, errors.New("verification backends are mutually exclusive")
	}
	if engine == nil || t.PublicURL == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", t.ListenAddr)
	if err != nil {
		return nil, err
	}
	v := verification.New(t.PublicURL, t.SiteKey, t.SecretKey, engine.Lookup, engine.Consume)
	srv := &http.Server{Addr: ln.Addr().String(), Handler: v.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal("Verification server stopped", zap.Error(err))
		}
	}()
	return srv, nil
}
