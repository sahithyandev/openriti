// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		logger.Error("Failed to load in-cluster Kubernetes configuration", "error", err)
		os.Exit(1)
	}
	kubeClient, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		logger.Error("Failed to create Kubernetes client", "error", err)
		os.Exit(1)
	}
	backend, err := NewGitHubBackend(GitHubConfig{
		APIURL:         envOrDefault("GITHUB_API_URL", "https://api.github.com"),
		AppID:          os.Getenv("GITHUB_APP_ID"),
		InstallationID: os.Getenv("GITHUB_INSTALLATION_ID"),
		PrivateKey:     []byte(os.Getenv("GITHUB_PRIVATE_KEY")),
		Ledger:         NewKubernetesRunLedger(kubeClient, os.Getenv("MODULE_NAMESPACE")),
	})
	if err != nil {
		logger.Error("GitHub Actions adapter configuration is invalid", "error", err)
		os.Exit(1)
	}
	capabilities := []string{"logs", "cancel", "delete"}
	server := &http.Server{Addr: envOrDefault("MODULE_LISTEN_ADDRESS", ":8080"), Handler: NewServer(logger, capabilities, backend).Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("HTTP server shutdown failed", "error", err)
		}
	}()
	logger.Info("Starting GitHub Actions workflow engine adapter", "address", server.Addr, "capabilities", capabilities)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("HTTP server failed", "error", err)
		os.Exit(1)
	}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}
