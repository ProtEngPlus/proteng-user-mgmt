package main

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/protengplus/proteng-user-mgmt/apis/routes"
	"github.com/protengplus/proteng-user-mgmt/configs"
	"github.com/protengplus/proteng-user-mgmt/database"
	"github.com/protengplus/proteng-user-mgmt/internal/logger"
	"github.com/protengplus/proteng-user-mgmt/internal/metrics"
	"github.com/protengplus/proteng-user-mgmt/repositories"
	"go.uber.org/zap"

	ginzap "github.com/gin-contrib/zap"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"

	rmqConsumer "github.com/protengplus/proteng-user-mgmt/internal/rabbitmq/consumer"
)

func main() {
	logger.InitZap()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	configs.AutomaticLoadEnv()

	gin.SetMode(gin.ReleaseMode)
	router := gin.New()

	// database
	err := database.ConnectWithRetry(database.ConnectToDB, 5, 10*time.Second)
	if err != nil {
		logrus.Fatalf("Failed to connect to database: %v", err)
	}

	userRepository := repositories.NewUserRepository()
	refreshTokenRepository := repositories.NewRefreshTokenRepository()
	authAttemptRepository := repositories.NewAuthAttemptRepository()

	if err := userRepository.EnsureIndexes(); err != nil {
		logger.Zap.Error("failed to ensure user email index", zap.Error(err))
	}
	if err := refreshTokenRepository.EnsureIndexes(); err != nil {
		logger.Zap.Error("failed to ensure refresh token indexes", zap.Error(err))
	}
	if err := authAttemptRepository.EnsureIndexes(); err != nil {
		logger.Zap.Error("failed to ensure auth attempt indexes", zap.Error(err))
	}

	temp := template.Must(template.ParseGlob("templates/*.html"))

	// rabbitmq
	rabbitConsumer := rmqConsumer.NewConsumer(userRepository, temp)

	amqpURL := configs.Config.RabbitMqUrl
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		err := rabbitConsumer.RunConsumer(ctx, amqpURL, configs.Config.JobQueue)
		if err != nil {
			logger.Fatalf("Error in RabbitMQ Consumer: %v", err)
		}
	}()

	// logging middleware
	router.Use(ginzap.GinzapWithConfig(logger.Zap, &ginzap.Config{
		TimeFormat: time.RFC3339,
		UTC:        true,
		SkipPaths:  []string{"/metrics", "/health"},
	}))

	//health check
	router.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"message": "ok", "environment": configs.Config.Env})
	})

	// metrics, registered before the timing middleware so a scrape does not measure itself
	router.GET("/metrics", metrics.Handler())
	router.Use(metrics.Middleware())

	// routes
	routes.UserRoute(router, userRepository)
	routes.AuthRoute(router, userRepository, refreshTokenRepository, authAttemptRepository, temp)

	// panic recovery
	router.Use(ginzap.RecoveryWithZap(logger.Zap, true))

	// start server
	httpPort := configs.Config.HttpPort
	logger.Zap.Info("proteng-user-mgmt is running on :" + httpPort)

	srv := &http.Server{Addr: ":" + httpPort, Handler: router}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("Failed to start server: %v", err)
		}
	}()

	<-ctx.Done()
	logger.Zap.Info("Shutdown signal received, draining...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Errorf("HTTP server shutdown: %v", err)
	}

	select {
	case <-consumerDone:
	case <-shutdownCtx.Done():
		logger.Errorf("Consumer did not stop before shutdown timeout")
	}
	logger.Zap.Info("proteng-user-mgmt stopped")
}
