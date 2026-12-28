package telosd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/telos-org/telos/internal/sessionapi"
)

const rootWorkerReconcileInterval = 5 * time.Second

func Run(ctx context.Context, cfg Config, runtime sessionapi.RuntimeIdentity) error {
	cfg, err := NormalizeConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(SessionsRoot(cfg.Root), 0o755); err != nil {
		return fmt.Errorf("create sessions root: %w", err)
	}

	baseStore := sessionapi.NewFileStore(SessionsRoot(cfg.Root), sessionapi.RuntimeCloud)
	baseStore.PackageRoot = os.Getenv("TELOS_PACKAGE_ROOT")
	substrate, err := newSessionSubstrate(cfg)
	if err != nil {
		return err
	}
	materializer := newApplyPackageMaterializer(baseStore.PackageRoot, cfg.Auth.Token)
	defaults := cloudControllerDefaults()
	rootID := os.Getenv("TELOS_SESSION_ID")
	if b := cfg.Bootstrap; b != nil {
		if err := b.configure(materializer); err != nil {
			return err
		}
		baseStore.PackageRoot = b.PackageRoot
		rootID = b.ID
		defaults = controllerDefaults{Model: b.Inference.Model, Thinking: b.Inference.Thinking, AgentTimeoutSec: b.AgentTimeoutSec}
	}
	if err := installAddedSkills(ctx, materializer); err != nil {
		return err
	}
	reconciler := newControllerReconciler(baseStore, substrate, materializer, defaults)
	if b := cfg.Bootstrap; b != nil {
		reconciler.models = b.Models
		if err := b.prepare(ctx, baseStore, materializer); err != nil {
			return fmt.Errorf("bootstrap session: %w", err)
		}
	}
	if err := baseStore.RecoverCommands(); err != nil {
		log.Printf("recover commands: %v", err)
	}
	if err := reconciler.ensureRootWorkers("server_started"); err != nil {
		log.Printf("ensure root workers: %v", err)
	}
	startRootWorkerReconciler(ctx, reconciler)
	// TODO(rohangpta): Remove once no server is provisioned with an environment-only bootstrap.
	if cfg.Bootstrap == nil {
		startSessionBootstrapReconciler(ctx, reconciler, materializer)
	}

	mux := http.NewServeMux()
	authorizer := sessionapi.NewBearerAuthorizer(baseStore, cfg.Auth.Token)
	sessionapi.RegisterRoutes(mux, reconciler, authorizer, runtime)
	mux.HandleFunc("GET /api/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if rootID != "" && !baseStore.WorkerReady(rootID) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer ln.Close()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func startRootWorkerReconciler(ctx context.Context, reconciler *controllerReconciler) {
	go func() {
		ticker := time.NewTicker(rootWorkerReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := reconciler.ensureRootWorkers("worker_supervision"); err != nil {
					log.Printf("ensure root workers: %v", err)
				}
			}
		}
	}()
}
