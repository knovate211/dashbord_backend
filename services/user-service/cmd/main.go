package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	pkgconfig "github.com/knovate211/pkg/config"
	pkgdb "github.com/knovate211/pkg/database"
	pkglog "github.com/knovate211/pkg/logger"
	"github.com/knovate211/proto/codec" // register JSON codec
	userv1 "github.com/knovate211/proto/user/v1"

	"github.com/knovate211/user-service/internal/handler"
	"github.com/knovate211/user-service/internal/repository"
)

func main() {
	codec.Register()
	cfg := loadConfig()
	log := pkglog.New(cfg.logLevel)
	defer log.Sync() //nolint:errcheck

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ── PostgreSQL ──────────────────────────────────────────────────────────
	pool, err := pkgdb.NewPostgresPool(ctx, cfg.postgresDSN)
	if err != nil {
		log.Fatal("connect postgres", zap.Error(err))
	}
	defer pool.Close()
	log.Info("postgres connected")

	// ── Build layers ─────────────────────────────────────────────────────────
	repo := repository.New(pool)

	// The tables come from services/user-service/migrations, applied by the
	// db-migrate container before this service starts. Only seed data is
	// written here, because it needs Go (bcrypt, quiz_seed_data.go).
	if err := repo.SeedDefaultAdmins(ctx); err != nil {
		log.Fatal("seed default admins failed (have the migrations run?)", zap.Error(err))
	}
	if err := repo.SyncQuizKeys(ctx); err != nil {
		log.Fatal("sync quiz keys failed (have the migrations run?)", zap.Error(err))
	}
	log.Info("default admins and quiz keys are in place")

	h := handler.New(repo, log)

	// ── gRPC server ──────────────────────────────────────────────────────────
	lis, err := net.Listen("tcp", fmt.Sprintf(":%s", cfg.grpcPort))
	if err != nil {
		log.Fatal("listen", zap.Error(err))
	}

	srv := grpc.NewServer()
	userv1.RegisterUserServiceServer(srv, h)
	reflection.Register(srv) // for grpcurl / Postman

	log.Info("user-service starting", zap.String("port", cfg.grpcPort))

	go func() {
		if err := srv.Serve(lis); err != nil {
			log.Error("serve failed", zap.Error(err))
		}
	}()

	// ── Graceful shutdown ─────────────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info("shutting down user-service...")
	srv.GracefulStop()
	log.Info("user-service stopped")
}

type config struct {
	postgresDSN string
	grpcPort    string
	logLevel    string
}

func loadConfig() config {
	return config{
		postgresDSN: pkgconfig.Env("POSTGRES_DSN", "postgres://skillofide:password@localhost:5432/skillofide?sslmode=disable"),
		grpcPort:    pkgconfig.Env("GRPC_PORT", "50055"),
		logLevel:    pkgconfig.Env("LOG_LEVEL", "info"),
	}
}
